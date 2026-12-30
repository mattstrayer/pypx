package changelog

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
)

// maxRevalidationBytes bounds the extra data in a changelog row. Reads without
// validators or room for a decoded snapshot are made unconditionally next time.
const maxRevalidationBytes = 3 << 20

// Representation is the decoded part of a forge response needed to replay a
// 304. A compare, for example, keeps commit summaries, not the upstream patch.
type Representation struct {
	ETag         string          `json:"etag,omitempty"`
	LastModified string          `json:"last_modified,omitempty"`
	Value        json.RawMessage `json:"value,omitempty"`
	TooLarge     bool            `json:"too_large,omitempty"`
}

// Revalidation collects the representations read by one changelog build.
type Revalidation struct {
	previous map[string]Representation
	mu       sync.Mutex
	next     map[string]Representation
	bytes    int
}

type revalidationKey struct{}
type readKey struct{}

func WithRevalidation(ctx context.Context, previous map[string]Representation) (context.Context, *Revalidation) {
	r := &Revalidation{previous: previous, next: make(map[string]Representation)}
	return context.WithValue(ctx, revalidationKey{}, r), r
}

func (r *Revalidation) Snapshot() map[string]Representation {
	r.mu.Lock()
	defer r.mu.Unlock()
	// A lower-priority source can still be unwinding after the registry returns.
	snapshot := make(map[string]Representation, len(r.next))
	for key, value := range r.next {
		snapshot[key] = value
	}
	return snapshot
}

type read struct {
	previous Representation
	current  Representation
}

// ErrNotModified is returned to the forge client for a conditional 304. The
// client lets it through (as a healthy response for its breaker); Revalidate
// consumes it and supplies the decoded value instead of reading an empty body.
var ErrNotModified = errors.New("upstream representation not modified")

// Revalidate scopes exactly one GET. key identifies both the endpoint (with
// query) and the decoded representation across builds. Outside a changelog
// build, fetch runs unchanged.
func Revalidate[T any](ctx context.Context, key string, fetch func(context.Context) (T, error)) (T, error) {
	session, ok := ctx.Value(revalidationKey{}).(*Revalidation)
	if !ok {
		return fetch(ctx)
	}

	var saved T
	old := session.previous[key]
	if !old.TooLarge && json.Unmarshal(old.Value, &saved) != nil {
		old = Representation{}
	}
	r := &read{previous: old}
	value, err := fetch(context.WithValue(ctx, readKey{}, r))
	next := r.current
	switch {
	case errors.Is(err, ErrNotModified):
		next.Value, next.TooLarge = old.Value, old.TooLarge
		value, err = saved, nil
		if next.TooLarge {
			err = ErrFileTooLarge
		}
	case errors.Is(err, ErrFileTooLarge):
		next.TooLarge = true
	case err != nil:
		return value, err
	case next.ETag != "" || next.LastModified != "":
		var encodeErr error
		next.Value, encodeErr = json.Marshal(value)
		if encodeErr != nil {
			return value, err
		}
	}

	if (next.ETag != "" || next.LastModified != "") && ctx.Err() == nil {
		size := len(key) + len(next.ETag) + len(next.LastModified) + len(next.Value)
		session.mu.Lock()
		if size <= maxRevalidationBytes-session.bytes {
			session.next[key] = next
			session.bytes += size
		}
		session.mu.Unlock()
	}
	return value, err
}

// ConditionalGET adds the saved validators only for a scoped read. A 304 may
// omit validators, so retain the originals unless the server updates them.
func ConditionalGET(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	r, ok := req.Context().Value(readKey{}).(*read)
	if !ok {
		return send(req)
	}
	if r.previous.ETag != "" {
		req.Header.Set("If-None-Match", r.previous.ETag)
	}
	if r.previous.LastModified != "" {
		req.Header.Set("If-Modified-Since", r.previous.LastModified)
	}
	resp, err := send(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusNotModified {
		r.current.ETag = resp.Header.Get("ETag")
		r.current.LastModified = resp.Header.Get("Last-Modified")
	}
	if resp.StatusCode == http.StatusNotModified && (r.previous.ETag != "" || r.previous.LastModified != "") {
		if r.current.ETag == "" {
			r.current.ETag = r.previous.ETag
		}
		if r.current.LastModified == "" {
			r.current.LastModified = r.previous.LastModified
		}
		_ = resp.Body.Close()
		return nil, ErrNotModified
	}
	return resp, nil
}
