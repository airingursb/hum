package store

import (
	"context"
	"sort"
	"strings"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

// LevelRouter routes multipart uploads like every other key (#181 section
// 6, "级别路由的分片方法"): an upload of staging/l{n}/... runs on level n's
// backend under that backend's key, so the parts of a restricted file never
// pass through a lower level's bucket. humd hands the router to core as its
// ObjectStore, and core finds multipart support with a type assertion, so
// without these methods a deployment with a level config would have no
// multipart uploads at all.
var _ MultipartStore = (*LevelRouter)(nil)

// errNoMultipart is the answer when the backend of a key cannot take
// multipart uploads: the same UNAVAILABLE a store without the interface
// gets (core.MultipartStore). FSStore and S3Store both have it, so this
// only happens with a test or third-party backend.
func errNoMultipart() error {
	return &core.Error{Code: apierr.Unavailable, Message: "multipart uploads are not enabled on this server"}
}

// multipart is the backend and backend key of upload key, which must be a
// staging key (the backends refuse other keys themselves too).
func (r *LevelRouter) multipart(key string) (MultipartStore, string, error) {
	if err := checkStagingKey(key); err != nil {
		return nil, "", err
	}
	rt, err := r.route(key)
	if err != nil {
		return nil, "", err
	}
	ms, ok := rt.store.(MultipartStore)
	if !ok {
		return nil, "", errNoMultipart()
	}
	return ms, rt.key(key), nil
}

func (r *LevelRouter) CreateMultipart(ctx context.Context, key string) (string, error) {
	ms, k, err := r.multipart(key)
	if err != nil {
		return "", err
	}
	return ms.CreateMultipart(ctx, k)
}

func (r *LevelRouter) SignPart(ctx context.Context, key, id string, plan PartPlan, partNumber int, size int64, ttl time.Duration) (SignedPart, error) {
	ms, k, err := r.multipart(key)
	if err != nil {
		return SignedPart{}, err
	}
	return ms.SignPart(ctx, k, id, plan, partNumber, size, ttl)
}

func (r *LevelRouter) ListParts(ctx context.Context, key, id string, marker int) (PartPage, error) {
	ms, k, err := r.multipart(key)
	if err != nil {
		return PartPage{}, err
	}
	return ms.ListParts(ctx, k, id, marker)
}

func (r *LevelRouter) CompleteMultipart(ctx context.Context, key, id string, parts []CompletedPart) error {
	ms, k, err := r.multipart(key)
	if err != nil {
		return err
	}
	return ms.CompleteMultipart(ctx, k, id, parts)
}

func (r *LevelRouter) AbortMultipart(ctx context.Context, key, id string) error {
	ms, k, err := r.multipart(key)
	if err != nil {
		return err
	}
	return ms.AbortMultipart(ctx, k, id)
}

// routerListPage is how many uploads one ListMultipartUploads page of the
// router returns at most, as S3 does.
const routerListPage = 1000

// ListMultipartUploads lists the unfinished uploads under prefix across
// every route, with router keys (the route's prefix taken off), ordered by
// key then id and paged by the markers like S3. Unfinished uploads are few
// (they become void after core.MultipartUploadTTL), so each route that can
// hold keys under prefix is read to the end and the results are merged.
func (r *LevelRouter) ListMultipartUploads(ctx context.Context, prefix, keyMarker, idMarker string) (UploadPage, error) {
	var all []PendingUpload
	seen := map[route]bool{}
	for _, rt := range r.routesFor(prefix) {
		if seen[rt] {
			continue
		}
		seen[rt] = true
		ms, ok := rt.store.(MultipartStore)
		if !ok {
			continue // nothing can have been started there
		}
		km, im := "", ""
		for {
			page, err := ms.ListMultipartUploads(ctx, rt.key(prefix), km, im)
			if err != nil {
				return UploadPage{}, err
			}
			for _, u := range page.Uploads {
				k, ok := strings.CutPrefix(u.Key, rt.prefix)
				if !ok || !IsStagingKey(k) || !strings.HasPrefix(k, prefix) || !r.routesTo(k, rt) {
					continue // another route's key in a shared backend
				}
				u.Key = k
				all = append(all, u)
			}
			if !page.Truncated {
				break
			}
			km, im = page.NextKeyMarker, page.NextIDMarker
		}
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].Key != all[j].Key {
			return all[i].Key < all[j].Key
		}
		return all[i].ID < all[j].ID
	})
	var out UploadPage
	for _, u := range all {
		if keyMarker != "" && (u.Key < keyMarker || (u.Key == keyMarker && u.ID <= idMarker)) {
			continue
		}
		if len(out.Uploads) == routerListPage {
			out.Truncated = true
			last := out.Uploads[len(out.Uploads)-1]
			out.NextKeyMarker, out.NextIDMarker = last.Key, last.ID
			break
		}
		out.Uploads = append(out.Uploads, u)
	}
	return out, nil
}

// routesFor is every route that can hold keys under prefix: the main route
// and, unless prefix names one level (staging/l{n}/...), every level's. A
// prefix that stops inside the level segment (staging/l1) matches more than
// one level (l1, l10, ...), so it does not narrow.
func (r *LevelRouter) routesFor(prefix string) []route {
	_, rest, _ := strings.Cut(prefix, "/")
	_, _, levelEnded := strings.Cut(rest, "/")
	if lvl, ok, err := KeyLevel(prefix); err == nil && ok && levelEnded {
		if rt, ok := r.levels[lvl]; ok {
			return []route{rt}
		}
		return nil
	}
	out := []route{r.main}
	lvls := make([]core.Level, 0, len(r.levels))
	for l := range r.levels {
		lvls = append(lvls, l)
	}
	sort.Slice(lvls, func(i, j int) bool { return lvls[i] < lvls[j] })
	for _, l := range lvls {
		out = append(out, r.levels[l])
	}
	return out
}

// routesTo reports whether router key k is routed to rt. Two routes may
// share a backend and prefix (a level without its own route uses the main
// one): a listed upload belongs to the route its key resolves to.
func (r *LevelRouter) routesTo(k string, rt route) bool {
	got, err := r.route(k)
	return err == nil && got == rt
}
