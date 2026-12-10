package gowk

import (
	"context"
	"testing"
	"time"
)

// useMemoryTokenStore 把默认存储切成内存实现，供撤销/读取语义的单元测试使用。
func useMemoryTokenStore(t *testing.T) *defaultTokenStore {
	t.Helper()
	prev := _defaultTokenHandler
	store := &defaultTokenStore{Token: make(map[string]*Token)}
	_defaultTokenHandler = store
	t.Cleanup(func() { _defaultTokenHandler = prev })
	return store
}

func TestDeleteTokenRevokesInMemory(t *testing.T) {
	useMemoryTokenStore(t)
	ctx := context.Background()

	token := &Token{Value: "tk-1", LoginId: 7, Timeout: 3600, CreatedAt: time.Now().Unix()}
	if err := _defaultTokenHandler.StoreToken(ctx, token.Value, token); err != nil {
		t.Fatalf("StoreToken: %v", err)
	}
	if _, err := LoadToken(ctx, token.Value); err != nil {
		t.Fatalf("撤销前应能读到 token: %v", err)
	}

	if err := DeleteToken(ctx, token.Value); err != nil {
		t.Fatalf("DeleteToken: %v", err)
	}
	if _, err := LoadToken(ctx, token.Value); err == nil {
		t.Fatal("撤销后不应再读到 token")
	}
}

func TestDeleteTokenMissingIsIdempotent(t *testing.T) {
	useMemoryTokenStore(t)
	ctx := context.Background()

	if err := DeleteToken(ctx, "never-stored"); err != nil {
		t.Fatalf("撤销不存在的 token 应返回 nil，实际 %v", err)
	}
	if err := DeleteToken(ctx, ""); err != nil {
		t.Fatalf("空 token 应直接返回 nil，实际 %v", err)
	}
}

func TestLoadTokenRejectsExpired(t *testing.T) {
	useMemoryTokenStore(t)
	ctx := context.Background()

	token := &Token{Value: "tk-old", LoginId: 9, Timeout: 60, CreatedAt: time.Now().Add(-2 * time.Minute).Unix()}
	if err := _defaultTokenHandler.StoreToken(ctx, token.Value, token); err != nil {
		t.Fatalf("StoreToken: %v", err)
	}
	if _, err := LoadToken(ctx, token.Value); err == nil {
		t.Fatal("过期的 token 不应通过校验")
	}
}

func TestLoadTokenRejectsEmptyValue(t *testing.T) {
	useMemoryTokenStore(t)
	if _, err := LoadToken(context.Background(), ""); err == nil {
		t.Fatal("空 token 应返回错误，避免误命中存储")
	}
}
