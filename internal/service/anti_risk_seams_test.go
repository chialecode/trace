package service

import (
	"context"
	"testing"
	"time"

	"github.com/chialecode/trace/internal/download"
	"github.com/chialecode/trace/internal/site"
	"github.com/chialecode/trace/internal/site/bilibili"
	"github.com/chialecode/trace/internal/site/douyin"
	"github.com/chialecode/trace/internal/site/weibo"
	"github.com/chialecode/trace/internal/site/x"
	"github.com/chialecode/trace/internal/subscription"
)

// Compile-time cross-package seam assertions guaranteeing all six concrete types
// satisfy the exact hook and rate-limit contracts wired across site/download/service/subscription.
var (
	_ interface {
		SetOnListWorksFetched(func([]douyin.WorkDetail))
	} = (*douyin.Adapter)(nil)
	_ interface{ SetOnListPostsFetched(func([]x.Post)) }     = (*x.Adapter)(nil)
	_ interface{ SetOnListPostsFetched(func([]weibo.Post)) } = (*weibo.Adapter)(nil)
	_ interface {
		EnrichLongText(context.Context, weibo.Post) (weibo.Post, error)
	} = (*weibo.Client)(nil)
	_ interface {
		CacheBilibiliPlayPlan(string, int64, bilibili.PlaySelectionOptions, *bilibili.PlayPlan)
		ClearBilibiliPlayPlans()
	} = (*download.Manager)(nil)
	_ interface{ ClearProfileCache() }          = (*x.Client)(nil)
	_ interface{ IsLocalRateLimit() bool }      = (*x.RateLimitError)(nil)
	_ interface{ RateLimitResetAt() time.Time } = (*x.RateLimitError)(nil)
)

func TestXRateLimitErrorCrossPackageSeams(t *testing.T) {
	t.Parallel()
	resetAt := time.Now().Add(9 * time.Minute).Truncate(time.Second)

	localWrapped := &site.Error{
		Site: site.X,
		Kind: site.ErrKindRateLimited,
		Err: &x.RateLimitError{
			Operation: "UserTweets",
			Remaining: 1,
			ResetAt:   resetAt,
			Local:     true,
		},
	}
	if !subscription.IsLocalRateLimitError(localWrapped) {
		t.Fatalf("expected IsLocalRateLimitError(localWrapped) == true")
	}
	if got := subscription.ExtractRateLimitResetAt(localWrapped); !got.Equal(resetAt) {
		t.Fatalf("ExtractRateLimitResetAt(localWrapped) = %v, want %v", got, resetAt)
	}

	remoteWrapped := &site.Error{
		Site: site.X,
		Kind: site.ErrKindRateLimited,
		Err: &x.RateLimitError{
			Operation: "UserTweets",
			Remaining: 0,
			ResetAt:   resetAt,
			Local:     false,
		},
	}
	if subscription.IsLocalRateLimitError(remoteWrapped) {
		t.Fatalf("expected IsLocalRateLimitError(remoteWrapped) == false")
	}
	if got := subscription.ExtractRateLimitResetAt(remoteWrapped); !got.Equal(resetAt) {
		t.Fatalf("ExtractRateLimitResetAt(remoteWrapped) = %v, want %v", got, resetAt)
	}
}
