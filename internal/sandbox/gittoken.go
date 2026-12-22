package sandbox

import (
	"context"
	"strings"
	"sync"
)

// TokenCache keeps the GitHub token of a source for every session that shares it, so the source (the `gh` CLI) is
// not run for each. A token is kept until GitHub rejects it (Renew).
type TokenCache struct {
	source func(context.Context) string
	mu     sync.Mutex // also held while the source runs, so concurrent callers ask once
	token  string
	known  bool
}

// NewTokenCache returns a cache of the token that source returns.
func NewTokenCache(source func(context.Context) string) *TokenCache {
	return &TokenCache{source: source}
}

// Token returns the token, asking the source when it is not known yet. An empty answer is kept too: public repos
// need no token.
func (c *TokenCache) Token(ctx context.Context) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known {
		c.lookUp(ctx)
	}
	return c.token
}

// Renew returns the token to use after GitHub refused rejected: the cached one when it is already another, else a
// new answer of the source.
func (c *TokenCache) Renew(ctx context.Context, rejected string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.known || c.token == rejected {
		c.lookUp(ctx)
	}
	return c.token
}

// lookUp asks the source. The answer is kept for every session, so the cancellation of one call must not decide it.
func (c *TokenCache) lookUp(ctx context.Context) {
	c.token, c.known = c.source(context.WithoutCancel(ctx)), true
}

// authFailure reports whether message, the error of a git command, says that GitHub refused the credentials or
// asked for some.
func authFailure(message string) bool {
	m := strings.ToLower(message)
	for _, sign := range []string{"authentication failed", "invalid username or token", "could not read username", "returned error: 401"} {
		if strings.Contains(m, sign) {
			return true
		}
	}
	return false
}
