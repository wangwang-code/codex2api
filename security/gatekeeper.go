package security

import (
	"crypto/subtle"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

// DashboardGatekeeper 管理控制面板与管理接口的动态启用状态与超时自动关门。
type DashboardGatekeeper struct {
	mu            sync.RWMutex
	enabled       bool
	expiresAt     time.Time
	internalToken string
}

// NewDashboardGatekeeper 初始化控制面板门禁。
func NewDashboardGatekeeper(defaultEnabled bool, internalToken string) *DashboardGatekeeper {
	return &DashboardGatekeeper{
		enabled:       defaultEnabled,
		internalToken: strings.TrimSpace(internalToken),
	}
}

// IsOpen 检查控制面板当前是否处于开启放行状态。
func (g *DashboardGatekeeper) IsOpen() bool {
	if g == nil {
		return true
	}
	g.mu.RLock()
	defer g.mu.RUnlock()
	if !g.enabled {
		return false
	}
	if !g.expiresAt.IsZero() && time.Now().After(g.expiresAt) {
		return false
	}
	return true
}

// Set 显式开启或关闭控制面板，并可设置 TTL 自动关门时间。
func (g *DashboardGatekeeper) Set(enabled bool, ttl time.Duration) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.enabled = enabled
	if enabled && ttl > 0 {
		g.expiresAt = time.Now().Add(ttl)
	} else {
		g.expiresAt = time.Time{}
	}
}

// Status 返回门禁当前状态、到期时间戳与剩余有效秒数。
func (g *DashboardGatekeeper) Status() (enabled bool, expiresAt *time.Time, remainingSeconds int64) {
	if g == nil {
		return true, nil, -1
	}
	g.mu.RLock()
	defer g.mu.RUnlock()

	isOpen := g.enabled
	if isOpen && !g.expiresAt.IsZero() {
		rem := time.Until(g.expiresAt)
		if rem <= 0 {
			isOpen = false
			remainingSeconds = 0
		} else {
			remainingSeconds = int64(rem.Seconds())
			exp := g.expiresAt
			expiresAt = &exp
		}
	} else if isOpen {
		remainingSeconds = -1 // 永久开启直至手动关闭
	} else {
		remainingSeconds = 0
	}
	return isOpen, expiresAt, remainingSeconds
}

// IsLoopback 严格基于底层的 TCP RemoteAddr 校验是否来自本地回环 IP（防止 X-Forwarded-For 伪造）。
func IsLoopback(remoteAddr string) bool {
	host, _, err := net.SplitHostPort(remoteAddr)
	if err != nil {
		host = remoteAddr
	}
	ip := net.ParseIP(host)
	if ip != nil {
		return ip.IsLoopback()
	}
	return host == "localhost"
}

// ValidateInternalToken 进行固定时间比较，防止时序侧信道攻击。
func (g *DashboardGatekeeper) ValidateInternalToken(token string) bool {
	if g == nil {
		return false
	}
	expected := g.internalToken
	if expected == "" || token == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(token)) == 1
}

// DashboardGateMiddleware 当控制面板关闭时，直接阻断并返回 404 Not Found。
func DashboardGateMiddleware(g *DashboardGatekeeper) gin.HandlerFunc {
	return func(c *gin.Context) {
		if g != nil && !g.IsOpen() {
			c.AbortWithStatus(http.StatusNotFound)
			return
		}
		c.Next()
	}
}

// InternalLoopbackAuthMiddleware 强制校验：必须为真实 TCP 回环 IP + 携带正确的 Internal Control Token。
func InternalLoopbackAuthMiddleware(g *DashboardGatekeeper) gin.HandlerFunc {
	return func(c *gin.Context) {
		if !IsLoopback(c.Request.RemoteAddr) {
			c.AbortWithStatusJSON(http.StatusForbidden, gin.H{
				"error": "forbidden: loopback only",
			})
			return
		}

		authHeader := c.GetHeader("Authorization")
		token := strings.TrimPrefix(authHeader, "Bearer ")
		if token == "" {
			token = c.GetHeader("X-Internal-Token")
		}
		token = strings.TrimSpace(token)

		if g == nil || !g.ValidateInternalToken(token) {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{
				"error": "unauthorized: invalid or missing internal control token",
			})
			return
		}

		c.Next()
	}
}

// RegisterInternalDashboardRoutes 注册 /internal/dashboard 控制端点。
func (g *DashboardGatekeeper) RegisterInternalRoutes(r *gin.Engine) {
	group := r.Group("/internal/dashboard")
	group.Use(InternalLoopbackAuthMiddleware(g))

	group.GET("", func(c *gin.Context) {
		isOpen, exp, rem := g.Status()
		c.JSON(http.StatusOK, gin.H{
			"ok":                true,
			"enabled":           isOpen,
			"dashboard_active":  isOpen,
			"expires_at":        exp,
			"remaining_seconds": rem,
		})
	})

	type ToggleRequest struct {
		Enable     *bool `json:"enable"`
		TTLSeconds int64 `json:"ttl_seconds"`
	}

	group.POST("", func(c *gin.Context) {
		var req ToggleRequest
		if err := c.ShouldBindJSON(&req); err != nil {
			enableStr := c.DefaultQuery("enable", "")
			if enableStr != "" {
				enableVal := strings.EqualFold(enableStr, "true") || enableStr == "1"
				req.Enable = &enableVal
				ttlStr := c.DefaultQuery("ttl_seconds", "0")
				if t, parseErr := strconv.ParseInt(ttlStr, 10, 64); parseErr == nil {
					req.TTLSeconds = t
				}
			}
		}

		if req.Enable == nil {
			c.AbortWithStatusJSON(http.StatusBadRequest, gin.H{
				"error": "field 'enable' is required (JSON or query param)",
			})
			return
		}

		var ttl time.Duration
		if req.TTLSeconds > 0 {
			ttl = time.Duration(req.TTLSeconds) * time.Second
		}

		g.Set(*req.Enable, ttl)

		isOpen, exp, rem := g.Status()
		c.JSON(http.StatusOK, gin.H{
			"ok":                true,
			"enabled":           isOpen,
			"expires_at":        exp,
			"remaining_seconds": rem,
		})
	})
}
