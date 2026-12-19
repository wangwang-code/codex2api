package proxy

import (
	"context"
	"hash/crc32"
	"log"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codex2api/database"
	"github.com/codex2api/security/promptfilter"
	"github.com/gin-gonic/gin"
)

const (
	promptRiskTrustBypassAuditInterval = 10 * time.Minute
	promptRiskTrustReviewLeaseDuration = 30 * time.Second
)

var promptRiskTrustBypassAudit sync.Map  // subject key -> time.Time
var promptRiskTrustReviewLeases sync.Map // subject key -> time.Time lease expiry

func (h *Handler) promptRiskTrustPolicyForRequest(c *gin.Context) (database.PromptRiskTrustPolicy, string, bool) {
	if h == nil || h.store == nil || c == nil {
		return database.PromptRiskTrustPolicy{}, "", false
	}
	now := time.Now().UTC()
	// 先看签名身份（归属证据最强），再看 API Key。
	//
	// 两者都等于「一个人」：签名身份直接是平台用户；API Key 在本部署里是一 uid
	// 一把（shaft-{uid}），按密钥授信就是按人授信。
	//
	// 不看 client_ip：出口 IP 会被几十个互不相关的人共用，按 IP 授信等于让一个人
	// 的干净历史给同 IP 的所有人开绿灯。
	if raw, exists := c.Get(newAPIIdentityContextKey); exists {
		if identity, valid := raw.(verifiedNewAPIIdentityContext); valid {
			subjectKey := database.PromptRiskNewAPIUserSubjectKey(identity.Platform, identity.Identity.UserID)
			if policy, found := h.store.GetPromptRiskTrustPolicy(subjectKey, now); found {
				return policy, subjectKey, true
			}
		}
	}
	if apiKeyID := requestAPIKeyID(c); apiKeyID > 0 {
		subjectKey := strconv.FormatInt(apiKeyID, 10)
		if policy, found := h.store.GetPromptRiskTrustPolicy(subjectKey, now); found {
			return policy, subjectKey, true
		}
	}
	return database.PromptRiskTrustPolicy{}, "", false
}

func promptRiskTrustCanBypassReview(decision promptfilter.Decision, verdict promptfilter.Verdict, reviewText string) bool {
	if reviewText == "" || decision.Action != promptfilter.ActionAllow || verdict.Action != promptfilter.ActionAllow {
		return false
	}
	if len(decision.Errors) > 0 || verdict.ReviewError != "" || decision.Terminal || verdict.StrictHit || verdict.TerminalStrictHit || verdict.TerminalCategoryHit || verdict.SensitiveIntent {
		return false
	}
	threshold := verdict.Threshold
	if threshold <= 0 {
		threshold = promptfilter.DefaultThreshold
	}
	if decision.AuditScore >= threshold || decision.AuditRawScore >= threshold*2 {
		return false
	}
	return promptRiskTrustHasOnlyLowImpactAuditSignals(decision.Signals, verdict.Matched)
}

func promptRiskTrustHasOnlyLowImpactAuditSignals(signals []promptfilter.Signal, matches []promptfilter.Match) bool {
	for _, match := range matches {
		if !match.SignalOnly || match.Strict {
			return false
		}
	}
	for _, signal := range signals {
		if signal.TerminalCandidate || signal.StrikeEligible || signal.SuggestedAction == promptfilter.ActionWarn || signal.SuggestedAction == promptfilter.ActionBlock || len(signal.Matches) == 0 {
			return false
		}
		for _, match := range signal.Matches {
			if !match.SignalOnly || match.Strict {
				return false
			}
		}
	}
	return true
}

func promptRiskTrustShouldSuspend(decision promptfilter.Decision, verdict promptfilter.Verdict) bool {
	return decision.Action != promptfilter.ActionAllow || verdict.Action != promptfilter.ActionAllow ||
		decision.AuditScore > 0 || decision.AuditRawScore > 0 || len(decision.Signals) > 0 ||
		len(verdict.Matched) > 0
}

// promptRiskTrustCanIgnoreR18 reports whether the reviewer's only blocking
// evidence is an explicit R18 flag that the operator lets trusted subjects
// proceed through. Local deterministic evidence is never waived: a local hit,
// strict/terminal rule, or sidecar failure keeps the request blocked.
func promptRiskTrustCanIgnoreR18(cfg promptfilter.Config, local promptfilter.Verdict, reviewed promptfilter.Verdict, reviewText string) bool {
	if !cfg.Advanced.AdaptiveReview.TrustedIgnoreR18 || strings.TrimSpace(reviewText) == "" {
		return false
	}
	if !reviewed.Reviewed || reviewed.ReviewError != "" || !reviewed.ReviewFlagged || reviewed.Action != promptfilter.ActionBlock {
		return false
	}
	if reviewed.ReviewIsR18 == nil || !*reviewed.ReviewIsR18 {
		return false
	}
	if local.Action != promptfilter.ActionAllow || local.Score > 0 || local.RawScore > 0 || len(local.Matched) > 0 ||
		local.StrictHit || local.TerminalStrictHit || local.TerminalCategoryHit || local.SensitiveIntent || local.ReviewError != "" {
		return false
	}
	return true
}

func promptRiskTrustReviewPassed(verdict promptfilter.Verdict) bool {
	return verdict.ReviewModel != "" && verdict.ReviewError == "" && verdict.Action == promptfilter.ActionAllow &&
		(!verdict.ReviewFlagged || verdict.ReviewIgnoredR18)
}

func promptRiskTrustReviewShouldSuspend(verdict promptfilter.Verdict) bool {
	if verdict.ReviewError != "" || verdict.ReviewIgnoredR18 {
		return false
	}
	return verdict.ReviewFlagged || verdict.Action == promptfilter.ActionBlock
}

func promptRiskTrustReviewRequired(c *gin.Context, cfg promptfilter.Config, policy database.PromptRiskTrustPolicy, subjectKey string) bool {
	adaptive := cfg.Advanced.AdaptiveReview
	if policy.ID <= 0 || subjectKey == "" {
		return true
	}
	if !adaptive.Enabled {
		return policy.Source == database.PromptRiskTrustSourceAutomatic
	}
	now := time.Now().UTC()
	forceInterval := time.Duration(adaptive.ForceReviewIntervalMinutes) * time.Minute
	forceDue := policy.LastModelReviewAt == nil || forceInterval <= 0 || now.Sub(policy.LastModelReviewAt.UTC()) >= forceInterval
	if forceDue {
		return promptRiskTrustAcquireReviewLease(subjectKey, now)
	}
	if adaptive.SamplePercent <= 0 {
		return false
	}
	correlationID := ensurePromptPolicyRequestCorrelationID(c)
	bucket := crc32.ChecksumIEEE([]byte(subjectKey+"\x00"+correlationID)) % 100
	return int(bucket) < adaptive.SamplePercent && promptRiskTrustAcquireReviewLease(subjectKey, now)
}

func promptRiskTrustAcquireReviewLease(subjectKey string, now time.Time) bool {
	if subjectKey == "" {
		return true
	}
	sweepPromptRiskTrustReviewLeases(now)
	next := now.Add(promptRiskTrustReviewLeaseDuration)
	for {
		current, loaded := promptRiskTrustReviewLeases.LoadOrStore(subjectKey, next)
		if !loaded {
			return true
		}
		expiresAt, ok := current.(time.Time)
		if ok && now.Before(expiresAt) {
			return false
		}
		if promptRiskTrustReviewLeases.CompareAndSwap(subjectKey, current, next) {
			return true
		}
	}
}

// promptRiskTrustReleaseReviewLease 在持锁请求的模型审查失败时立即让出
// lease,避免同 subject 在剩余租期内跳过强制审查却没有任何一次审查真正
// 完成。调用方无法区分自己是否持锁;误释放他人在途 lease 的代价只是多一
// 次审查,朝安全侧失败。
func promptRiskTrustReleaseReviewLease(subjectKey string) {
	if subjectKey != "" {
		promptRiskTrustReviewLeases.Delete(subjectKey)
	}
}

var promptRiskTrustLeaseSweepAtNanos atomic.Int64

const promptRiskTrustLeaseSweepInterval = 10 * time.Minute

// sweepPromptRiskTrustReviewLeases 低频清扫早已过期的 lease 条目;过期条目
// 只在同 subject 再次请求时才会被覆写,静默离开的 subject 会永久占用内存。
func sweepPromptRiskTrustReviewLeases(now time.Time) {
	last := promptRiskTrustLeaseSweepAtNanos.Load()
	if now.UnixNano()-last < int64(promptRiskTrustLeaseSweepInterval) ||
		!promptRiskTrustLeaseSweepAtNanos.CompareAndSwap(last, now.UnixNano()) {
		return
	}
	promptRiskTrustReviewLeases.Range(func(key, value any) bool {
		if expiresAt, ok := value.(time.Time); !ok || now.Sub(expiresAt) > promptRiskTrustReviewLeaseDuration {
			promptRiskTrustReviewLeases.Delete(key)
		}
		return true
	})
}

func promptRiskTrustBypassedSignalNames(decision promptfilter.Decision, verdict promptfilter.Verdict) []string {
	if len(decision.Signals) == 0 && len(verdict.Matched) == 0 {
		return nil
	}
	names := make([]string, 0, len(decision.Signals)+len(verdict.Matched))
	for _, signal := range decision.Signals {
		names = append(names, signal.Detector)
	}
	for _, match := range verdict.Matched {
		names = append(names, match.Name)
	}
	return names
}

func (h *Handler) recordPromptRiskTrustBypass(c *gin.Context, policy database.PromptRiskTrustPolicy, subjectKey string, bypassedSignals []string) {
	if h == nil || h.db == nil || policy.ID <= 0 || subjectKey == "" {
		return
	}
	now := time.Now().UTC()
	if raw, ok := promptRiskTrustBypassAudit.Load(subjectKey); ok {
		if last, valid := raw.(time.Time); valid && now.Sub(last) < promptRiskTrustBypassAuditInterval {
			return
		}
	}
	promptRiskTrustBypassAudit.Store(subjectKey, now)
	if len(bypassedSignals) > 0 {
		// 带 signal-only 命中仍旁路是放宽后的新形态,把被旁路的信号名留在
		// 日志里,运营者才能追溯放宽是否被滥用。与 DB 审计共享同一节流窗口。
		log.Printf("adaptive prompt trust bypass with low-impact signals subject=%s signals=%v", subjectKey, bypassedSignals)
	}
	requestIDHash := promptfilter.StableEvidenceFingerprint("adaptive-trust-request", ensurePromptPolicyRequestCorrelationID(c))
	h.db.RunBackgroundTask(func(ctx context.Context) {
		_ = h.db.RecordPromptRiskTrustBypass(ctx, policy.ID, policy.SubjectType, subjectKey, requestIDHash)
	})
}

func (h *Handler) recordPromptRiskTrustModelReview(c *gin.Context, policy database.PromptRiskTrustPolicy, subjectKey string) {
	if h == nil || h.store == nil || policy.ID <= 0 || subjectKey == "" {
		return
	}
	now := time.Now().UTC()
	h.store.RecordPromptRiskTrustModelReview(subjectKey, now)
	if h.db == nil {
		return
	}
	requestIDHash := promptfilter.StableEvidenceFingerprint("adaptive-trust-model-review", ensurePromptPolicyRequestCorrelationID(c))
	h.db.RunBackgroundTask(func(ctx context.Context) {
		if err := h.db.RecordPromptRiskTrustModelReview(ctx, policy.ID, policy.SubjectType, subjectKey, requestIDHash); err != nil {
			log.Printf("record adaptive prompt trust model review failed policy=%d subject=%s: %v", policy.ID, subjectKey, err)
		}
	})
}

func (h *Handler) recordPromptRiskTrustR18Ignored(c *gin.Context, policy database.PromptRiskTrustPolicy, subjectKey string) {
	if h == nil || h.store == nil || policy.ID <= 0 || subjectKey == "" {
		return
	}
	now := time.Now().UTC()
	// Advance the forced-review clock in the runtime snapshot immediately so
	// subsequent R18 requests do not re-enter full review on every call.
	h.store.RecordPromptRiskTrustModelReview(subjectKey, now)
	if h.db == nil {
		return
	}
	requestIDHash := promptfilter.StableEvidenceFingerprint("adaptive-trust-r18-ignored", ensurePromptPolicyRequestCorrelationID(c))
	h.db.RunBackgroundTask(func(ctx context.Context) {
		if err := h.db.RecordPromptRiskTrustR18Ignored(ctx, policy.ID, policy.SubjectType, subjectKey, requestIDHash); err != nil {
			log.Printf("record adaptive prompt trust R18 ignore failed policy=%d subject=%s: %v", policy.ID, subjectKey, err)
		}
	})
}

func (h *Handler) suspendPromptRiskTrustPolicy(policy database.PromptRiskTrustPolicy, subjectKey, reason string) {
	if h == nil || h.store == nil || subjectKey == "" {
		return
	}
	h.store.RemovePromptRiskTrustPolicy(subjectKey)
	if h.db == nil || policy.ID <= 0 {
		return
	}
	score := policy.LastRiskScore
	if score < policy.RiskThreshold {
		score = policy.RiskThreshold
	}
	h.db.RunBackgroundTask(func(ctx context.Context) {
		if _, err := h.db.SuspendPromptRiskTrustPolicy(ctx, policy.SubjectType, subjectKey, reason, score, database.PromptRiskLevelElevated); err != nil {
			log.Printf("suspend adaptive prompt trust failed policy=%d subject=%s: %v", policy.ID, subjectKey, err)
		}
	})
}
