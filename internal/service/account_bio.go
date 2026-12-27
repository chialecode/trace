package service

import (
	"context"
	"strconv"
	"strings"
	"time"

	"trace.invalid/trace/internal/library"
	"trace.invalid/trace/internal/site"
	"trace.invalid/trace/internal/site/x"
	"trace.invalid/trace/internal/subscription"
)

func (b *Backend) AccountBio(subID, accountKey string, version int) (subscription.BioVersion, error) {
	if err := b.requireAnyLogin(); err != nil {
		return subscription.BioVersion{}, err
	}
	id, uid, err := site.ParseAccountKey(accountKey)
	if err != nil || version < 0 {
		return subscription.BioVersion{}, subscription.ErrBioAccount
	}
	return b.subs.Bio(subID, string(id), uid, version)
}

// Sample the profile once per creator queue. Bilibili's scheduled dynamics
// queue shares the video sweep's sample. Manual queues may target either list.
func (j *creatorListJob) sampleBio(ctx context.Context, env *queueStepEnv) (stepOutcome, bool) {
	b, entry, id := env.m.b, env.entry, env.siteID
	if j.bioSampled || b == nil || b.subs == nil || entry.rt.manualProbeOnce {
		return stepOutcome{}, false
	}
	j.bioSampled = true
	if entry.rec.Origin == QueueOriginFullCache && id == site.Bilibili && entry.rec.List == "dynamics" {
		return stepOutcome{}, false
	}
	if blocked, _ := env.m.siteBackoffOrQuotaEnd(id, env.m.clock.Now()); blocked {
		j.bioSampled = false
		return stepOutcome{}, false
	}
	uid := entry.rec.User
	var err error
	aborted := env.runUnlockedCancellable(ctx, false, nil, func(stepCtx context.Context) {
		if _, ok := b.subs.OwnerOf(string(id), uid); !ok {
			return
		}
		profileCtx, cancel := context.WithTimeout(stepCtx, 12*time.Second)
		defer cancel()
		err = b.cacheAccountBio(profileCtx, id, uid)
	})
	if aborted {
		j.bioSampled = false
		return stepOutcome{kind: stepAborted}, true
	}
	if err != nil {
		if out, stop := env.errorOutcomeLocked(j, err, false, true, nil); stop {
			return out, true
		}
		b.logError("CacheQueue.AccountBio", err)
	}
	return stepOutcome{}, false
}

func (b *Backend) cacheAccountBio(ctx context.Context, id site.ID, uid string) error {
	var text, website string
	switch id {
	case site.Bilibili:
		mid, err := strconv.ParseInt(uid, 10, 64)
		if err != nil {
			return err
		}
		profile, err := b.bili.UserCard(ctx, mid)
		if err != nil || !profile.BioPresent {
			return err
		}
		text = profile.Sign
	case site.Douyin:
		profile, err := b.douyin.GetUserProfile(ctx, uid)
		if err != nil {
			return err
		}
		b.recordAccountWorks(id, uid, profile.AwemeCount)
		if !profile.BioPresent || profile.IsBanned {
			return nil
		}
		text = profile.Signature
	case site.Weibo:
		profile, err := b.weibo.GetUserProfile(ctx, uid)
		if err != nil || !profile.BioPresent {
			return err
		}
		text = profile.Description
	case site.X:
		profile, err := b.x.GetUserByRestId(x.WithBypassProfileCache(ctx), uid)
		if err != nil || !profile.BioPresent {
			return err
		}
		text = profile.Description
		website, _ = subscription.ValidateCustomLinkURL(profile.WebsiteURL)
	default:
		return nil
	}
	clean := library.ScrubComparableManifestText(text)
	if clean == "" && strings.TrimSpace(text) != "" {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return b.subs.RecordBio(string(id), uid, clean, website)
}
