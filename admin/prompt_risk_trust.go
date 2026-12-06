package admin

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/codex2api/database"
	"github.com/gin-gonic/gin"
)

const promptRiskTrustSyncInterval = 30 * time.Second
const promptRiskTrustAdaptiveReconcileInterval = 5 * time.Minute

type promptRiskTrustPolicyRequest struct {
	DurationHours int    `json:"duration_hours"`
	RiskThreshold int    `json:"risk_threshold"`
	Reason        string `json:"reason"`
	// Source 留空等于 manual（管理员操作）。外部系统（翻译中间层）传
	// provisional，表示这是一次「预授信」——时长较短，等 codex2api 观测够了
	// 再升级成正式的 automatic 授信。
	Source string `json:"source"`
}

func (h *Handler) startPromptRiskTrustSync(ctx context.Context) {
	if h == nil || h.db == nil || h.store == nil {
		return
	}
	h.startDBBackgroundTaskWithParent(ctx, func(ctx context.Context) {
		ticker := time.NewTicker(promptRiskTrustSyncInterval)
		defer ticker.Stop()
		lastError := ""
		lastAdaptiveReconcile := time.Time{}
		for {
			promptFilterConfig := h.store.GetPromptFilterConfig()
			advanced := promptFilterConfig.Advanced.AdaptiveReview
			now := time.Now().UTC()
			var policies []*database.PromptRiskTrustPolicy
			var err error
			if promptFilterConfig.Review.Enabled && advanced.Enabled && (lastAdaptiveReconcile.IsZero() || now.Sub(lastAdaptiveReconcile) >= promptRiskTrustAdaptiveReconcileInterval) {
				policies, err = h.db.ReconcileAdaptivePromptRiskTrustPolicies(ctx, database.PromptRiskTrustAdaptiveOptions{
					MinCleanReviews: advanced.MinCleanReviews, MinObservationHours: advanced.MinObservationHours,
					TrustDurationHours: advanced.TrustDurationHours, ReactivationCleanReviews: advanced.ReactivationCleanReviews,
					ReactivationCooldownHours: advanced.ReactivationCooldownHours, RiskThreshold: 35,
				})
				if err == nil {
					lastAdaptiveReconcile = now
				}
			} else {
				policies, err = h.db.ReconcilePromptRiskTrustPolicies(ctx)
			}
			if err != nil {
				if message := err.Error(); message != lastError {
					log.Printf("prompt risk adaptive trust sync failed: %v", err)
					lastError = message
				}
			} else {
				h.store.ReplacePromptRiskTrustPolicies(policies)
				lastError = ""
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

func (h *Handler) refreshPromptRiskTrustSnapshot(ctx context.Context) error {
	policies, err := h.db.ReconcilePromptRiskTrustPolicies(ctx)
	if err != nil {
		return err
	}
	h.store.ReplacePromptRiskTrustPolicies(policies)
	return nil
}

func (h *Handler) UpsertPromptRiskTrustPolicy(c *gin.Context) {
	subjectType := strings.TrimSpace(c.Param("subject_type"))
	subjectKey := strings.TrimSpace(c.Param("subject_key"))
	// 只对「一个人」这个粒度开放：按用户发的密钥（shaft-{uid}）或已签名身份。
	// 按出口 IP 授信会让同 IP 的所有人一起跳过复核，所以这里直接拒绝。
	if !database.PromptRiskTrustAdaptiveSubjectEligible(subjectType) || subjectKey == "" {
		writeError(c, http.StatusBadRequest, "仅 API Key 与已签名身份画像可启用自适应可信策略（出口 IP 不可）")
		return
	}
	var req promptRiskTrustPolicyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeError(c, http.StatusBadRequest, "请求体无效")
		return
	}
	req.Reason = strings.TrimSpace(req.Reason)
	if req.Reason == "" {
		writeError(c, http.StatusBadRequest, "请填写启用自适应可信策略的原因")
		return
	}
	req.Source = strings.ToLower(strings.TrimSpace(req.Source))
	switch req.Source {
	case "":
		req.Source = database.PromptRiskTrustSourceManual
	case database.PromptRiskTrustSourceManual, database.PromptRiskTrustSourceProvisional:
		// 允许。automatic 只能由后台自适应评估自己产生，不接受外部指定。
	default:
		writeError(c, http.StatusBadRequest, "可信策略来源只能是 manual 或 provisional")
		return
	}
	if req.DurationHours <= 0 {
		req.DurationHours = 24
	}
	if req.DurationHours > 3650*24 {
		writeError(c, http.StatusBadRequest, "自适应可信期限不能超过 3650 天")
		return
	}
	if req.RiskThreshold <= 0 {
		req.RiskThreshold = 35
	}
	if req.RiskThreshold > 100 {
		writeError(c, http.StatusBadRequest, "恢复审核阈值不能超过 100")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	profile, err := h.db.GetPromptRiskProfile(ctx, subjectType, subjectKey)
	if errors.Is(err, sql.ErrNoRows) && subjectType == database.PromptRiskSubjectAPIKey {
		if keyID, parseErr := strconv.ParseInt(subjectKey, 10, 64); parseErr == nil && keyID > 0 {
			if apiKey, keyErr := h.db.GetAPIKeyByID(ctx, keyID); keyErr == nil && apiKey != nil {
				profile = &database.PromptRiskProfile{
					SubjectType: subjectType,
					SubjectKey:  subjectKey,
					APIKeyID:    apiKey.ID,
					APIKeyName:  apiKey.Name,
					RiskLevel:   database.PromptRiskLevelObserved,
				}
				err = nil
			}
		}
	}
	if errors.Is(err, sql.ErrNoRows) {
		writeError(c, http.StatusNotFound, "人员画像不存在")
		return
	}
	if err != nil {
		writeInternalError(c, err)
		return
	}
	// api_key 画像的 is_person 是 false（它不是身份目录里的「人」），但一把
	// shaft-{uid} 就是一个 uid。中间层给付费用户授信走的就是这个维度，
	// 所以这里只要求「该主体类型可参与降频」，签名身份那条路仍要求是真人。
	if !database.PromptRiskTrustAdaptiveSubjectEligible(subjectType) {
		writeError(c, http.StatusBadRequest, "该画像维度不参与自适应降频")
		return
	}
	if subjectType == database.PromptRiskSubjectNewAPIUser && (!profile.IsPerson || profile.NewAPIUserID == "") {
		writeError(c, http.StatusBadRequest, "该画像不是可验证的人员身份")
		return
	}
	if profile.RiskScore >= req.RiskThreshold || profile.RiskLevel == database.PromptRiskLevelHigh || profile.RiskLevel == database.PromptRiskLevelCritical {
		writeError(c, http.StatusConflict, "当前画像风险已达到重新审核阈值，不能启用模型复核豁免")
		return
	}
	requested := time.Now().UTC().Add(time.Duration(req.DurationHours) * time.Hour)
	if req.Source == database.PromptRiskTrustSourceProvisional {
		// 预授信只做「垫底」，不做「截断」：如果 codex2api 已经把这条升级成
		// 更长的正式授信，中间层定时续期时不能把它打回 24 小时。
		if existing, getErr := h.db.GetPromptRiskTrustPolicy(ctx, subjectType, subjectKey); getErr == nil &&
			existing != nil && existing.Status == database.PromptRiskTrustStatusActive && existing.ValidUntil.After(requested) {
			c.JSON(http.StatusOK, gin.H{"policy": existing, "shortened": false})
			return
		}
	}
	policy, err := h.db.UpsertPromptRiskTrustPolicy(ctx, database.PromptRiskTrustPolicyInput{
		SubjectType: subjectType, SubjectKey: subjectKey, Reason: req.Reason, Source: req.Source,
		RiskThreshold: req.RiskThreshold, ValidUntil: requested,
	})
	if err != nil {
		writeError(c, http.StatusBadRequest, err.Error())
		return
	}
	if err := h.refreshPromptRiskTrustSnapshot(ctx); err != nil {
		writeInternalError(c, err)
		return
	}
	policy, err = h.db.GetPromptRiskTrustPolicy(ctx, subjectType, subjectKey)
	if err != nil {
		writeInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"policy": policy})
}

func (h *Handler) RevokePromptRiskTrustPolicy(c *gin.Context) {
	subjectType := strings.TrimSpace(c.Param("subject_type"))
	subjectKey := strings.TrimSpace(c.Param("subject_key"))
	if !database.PromptRiskTrustAdaptiveSubjectEligible(subjectType) || subjectKey == "" {
		writeError(c, http.StatusBadRequest, "自适应可信标识无效")
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	policy, err := h.db.RevokePromptRiskTrustPolicy(ctx, subjectType, subjectKey, "管理员撤销自适应可信策略")
	if errors.Is(err, sql.ErrNoRows) {
		writeError(c, http.StatusNotFound, "自适应可信策略不存在")
		return
	}
	if err != nil {
		writeInternalError(c, err)
		return
	}
	if err := h.refreshPromptRiskTrustSnapshot(ctx); err != nil {
		writeInternalError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{"policy": policy})
}

func (h *Handler) ListPromptRiskTrustPolicies(c *gin.Context) {
	page := positiveQueryInt(c, "page", 1)
	pageSize := positiveQueryInt(c, "page_size", 50)
	subjectType := strings.TrimSpace(c.Query("subject_type"))
	status := strings.TrimSpace(c.Query("status"))
	q := strings.TrimSpace(c.Query("q"))
	ctx, cancel := context.WithTimeout(c.Request.Context(), 5*time.Second)
	defer cancel()
	policies, total, err := h.db.ListPromptRiskTrustPolicies(ctx, database.PromptRiskTrustPolicyQuery{
		Page:        page,
		PageSize:    pageSize,
		SubjectType: subjectType,
		Status:      status,
		Query:       q,
	})
	if err != nil {
		writeInternalError(c, err)
		return
	}
	if policies == nil {
		policies = []*database.PromptRiskTrustPolicy{}
	}
	c.JSON(http.StatusOK, gin.H{
		"policies":  policies,
		"total":     total,
		"page":      page,
		"page_size": pageSize,
	})
}
