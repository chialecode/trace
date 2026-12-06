package library

import (
	"context"

	"trace.invalid/trace/internal/site"
)

type fakePlayURLProvider struct {
	playURL func(ctx context.Context, bvid string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, error)
}

func (f fakePlayURLProvider) PlayURL(ctx context.Context, bvid string, cid int64, opts site.PlaySelectionOptions) (site.PlayPlan, error) {
	return f.playURL(ctx, bvid, cid, opts)
}
