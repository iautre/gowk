package gowk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
)

const ContextTokenKey = "ATOKEN_CONTEXT_TOKEN_KEY"
const ContextTokenValueKey = "ATOKEN_CONTEXT_TOKEN_VALUE_KEY"
const ContextLoginIdKey = "ATOKEN_CONTEXT_LOGIN_ID_KEY"
const ContextBasicAuthKey = "ATOKEN_BASIC_AUTH_KEY"

var _defaultTokenHandler TokenHandler
var _defaultTokenTimeout int64 = 30 * 24 * 60 * 60

// _basicAuthValidator 由业务层注册，用于校验 Basic Auth 凭据。
// 若未注册则拒绝所有 Basic Auth 请求。
var _basicAuthValidator func(decoded string) bool

// SetBasicAuthValidator 注册 Basic Auth 凭据校验函数。
func SetBasicAuthValidator(f func(decoded string) bool) {
	_basicAuthValidator = f
}

type Token struct {
	Value     string `json:"value"`
	Name      string `json:"name"`
	Timeout   int64  `json:"timeout"`
	LoginId   int64  `json:"loginId"`
	Device    string `json:"device"`
	CreatedAt int64  `json:"createdAt"`
}

func CheckLoginMiddleware() gin.HandlerFunc {
	return CheckLogin
}

func CheckLogin(ctx *gin.Context) {
	var token *Token
	var err error

	authHeader := ctx.GetHeader("Authorization")
	if authHeader != "" {
		if after, ok := strings.CutPrefix(authHeader, "Bearer "); ok {
			tokenValue := after
			if tokenValue != "" {
				token, err = _defaultTokenHandler.LoadToken(ctx, tokenValue)
				if err == nil && token != nil {
					token.setContextToken(ctx, token)
					ctx.Next()
					return
				}
			}
		}
		if after, ok := strings.CutPrefix(authHeader, "Basic "); ok {
			auth := after
			if auth != "" {
				decoded, decErr := base64.StdEncoding.DecodeString(auth)
				if decErr == nil && _basicAuthValidator != nil && _basicAuthValidator(string(decoded)) {
					ctx.Set(ContextBasicAuthKey, string(decoded))
					ctx.Next()
					return
				}
			}
		}
	}

	oidcJwt, cookieErr := ctx.Cookie("oidc_jwt")
	if cookieErr == nil && oidcJwt != "" {
		token, err = _defaultTokenHandler.LoadToken(ctx, oidcJwt)
		if err == nil && token != nil {
			token.setContextToken(ctx, token)
			ctx.Next()
			return
		}
	}

	// 未带凭据、凭据无效、凭据过期都走这里：统一用 TokenError，让响应体里的
	// code 与 HTTP 状态码一致（此前是 NewError 的 99，客户端没法按 code 分支）。
	// 文案由调用方展示给终端用户，所以是中文，与其余错误体保持一种语言。
	Response(ctx, http.StatusUnauthorized, nil, TokenError("未认证或登录状态已失效"))
}

func SetTokenHandler(handler TokenHandler) {
	_defaultTokenHandler = handler
}

func SetTokenTimeout(timeout int64) {
	_defaultTokenTimeout = timeout
}

func Login(ctx *gin.Context, loginId int64) (string, error) {
	token := &Token{
		Value:     UUID(),
		Name:      "Bearer",
		Timeout:   _defaultTokenTimeout,
		LoginId:   loginId,
		CreatedAt: time.Now().Unix(),
	}
	loginWithOidcJwt(ctx, token)
	token.setContextToken(ctx, token)
	err := _defaultTokenHandler.StoreToken(ctx, token.Value, token)
	if err != nil {
		return "", err
	}
	return token.Value, nil
}

func loginWithOidcJwt(ctx *gin.Context, token *Token) {
	// 有效期与 token 自身超时保持一致；Secure 跟随部署协议，http 下必须为 false。
	ctx.SetCookie("oidc_jwt", token.Value, int(_defaultTokenTimeout), "/", "", cookieSecure, true)
}

func (t *Token) setContextToken(ctx *gin.Context, token *Token) {
	ctx.Set(ContextTokenKey, token)
	ctx.Set(ContextTokenValueKey, token.Value)
	ctx.Set(ContextLoginIdKey, token.LoginId)
}

// TokenValue 安全获取 token 字符串值，不存在时返回空字符串。
func TokenValue(ctx context.Context) string {
	v, _ := ctx.Value(ContextTokenValueKey).(string)
	return v
}

func TokenInfo(ctx context.Context) *Token {
	t, _ := ctx.Value(ContextTokenKey).(*Token)
	return t
}

// LoginId 安全获取登录 ID，不存在时返回 0。
func LoginId(ctx context.Context) int64 {
	v, _ := ctx.Value(ContextLoginIdKey).(int64)
	return v
}

// LoadToken 按 token 值读取会话，供中间件之外的鉴权路径复用（例如网关回调、
// 消息服务反查连接身份）。key 的拼接与过期判定由具体 TokenHandler 负责，
// 调用方不应再自行拼 Redis key。
func LoadToken(ctx context.Context, value string) (*Token, error) {
	if value == "" {
		return nil, errors.New("token 为空")
	}
	return _defaultTokenHandler.LoadToken(ctx, value)
}

// DeleteToken 按 token 值撤销会话。登出、单点退出、撤销授权都走这里，
// key 的拼接由具体 TokenHandler 负责。撤销一个不存在的 token 视为成功（幂等）。
func DeleteToken(ctx context.Context, value string) error {
	if value == "" {
		return nil
	}
	return _defaultTokenHandler.DeleteToken(ctx, value)
}

type TokenHandler interface {
	StoreToken(context.Context, string, *Token) error
	LoadToken(context.Context, string) (*Token, error)
	// DeleteToken 撤销一个 token。缺了它，登出只能由调用方自己拼 Redis key，
	// 存储格式一改就会静默失效（DEL 不存在的 key 不报错）。
	DeleteToken(context.Context, string) error
}

// defaultTokenStore 使用读写锁保护并发访问，并在 LoadToken 时检查过期。
type defaultTokenStore struct {
	mu    sync.RWMutex
	Token map[string]*Token
}

func (d *defaultTokenStore) StoreToken(_ context.Context, key string, token *Token) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.Token[key] = token
	return nil
}

func (d *defaultTokenStore) LoadToken(_ context.Context, key string) (*Token, error) {
	d.mu.RLock()
	v, ok := d.Token[key]
	d.mu.RUnlock()
	if !ok {
		return nil, errors.New("no token")
	}
	if v.Timeout > 0 && v.CreatedAt > 0 {
		if time.Now().Unix() > v.CreatedAt+v.Timeout {
			d.mu.Lock()
			delete(d.Token, key)
			d.mu.Unlock()
			return nil, errors.New("token expired")
		}
	}
	return v, nil
}

// DeleteToken 从内存表移除 token，不存在时直接返回 nil（登出必须幂等）。
func (d *defaultTokenStore) DeleteToken(_ context.Context, key string) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.Token, key)
	return nil
}

type redisTokenStore struct{}

const redisTokenPrefix = "ATOKEN_TOKEN_"

func (d *redisTokenStore) StoreToken(ctx context.Context, key string, token *Token) error {
	jsonData, err := json.Marshal(token)
	if err != nil {
		return fmt.Errorf("marshal token: %w", err)
	}
	return Redis().Set(ctx, redisTokenPrefix+key, string(jsonData), time.Duration(_defaultTokenTimeout)*time.Second).Err()
}

func (d *redisTokenStore) LoadToken(ctx context.Context, key string) (*Token, error) {
	jsonData, err := Redis().Get(ctx, redisTokenPrefix+key).Result()
	if err != nil {
		return nil, err
	}
	var token Token
	if err := json.Unmarshal([]byte(jsonData), &token); err != nil {
		return nil, err
	}
	return &token, nil
}

// DeleteToken 删除 Redis 里的 token。过期时间由 SET 时的 TTL 负责，
// 这里只做撤销；key 不存在时 Redis 返回 0，不当作错误。
func (d *redisTokenStore) DeleteToken(ctx context.Context, key string) error {
	r := Redis()
	if r == nil {
		// 选了 Redis 存储但客户端没就绪：明确报错，避免登出静默失效。
		return errors.New("redis 未就绪，无法撤销 token")
	}
	return r.Del(ctx, redisTokenPrefix+key).Err()
}

func init() {
	if HasRedis() {
		_defaultTokenHandler = &redisTokenStore{}
	} else {
		_defaultTokenHandler = &defaultTokenStore{
			Token: make(map[string]*Token),
		}
	}
}
