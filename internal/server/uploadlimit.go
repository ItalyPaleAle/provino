package server

import (
	"net/http"
	"sync"

	"github.com/italypaleale/provino/internal/auth"
)

// How long, in seconds, a refused upload is asked to wait, which is about as long as an upload in progress takes to finish
const uploadRetryAfter = "5"

// uploadLimiter limits how many uploads this instance handles at once
// Every upload writes up to two temporary copies of its image, so without a limit the uploads of many callers together could fill the disk
type uploadLimiter struct {
	limit int

	lock  sync.Mutex
	total int
	// Uploads in progress of each caller, by subject
	callers map[string]int
}

func newUploadLimiter(limit int) *uploadLimiter {
	return &uploadLimiter{
		limit:   limit,
		callers: make(map[string]int),
	}
}

// Middleware refuses an upload when too many are in progress, before its body is read
// It runs after authentication, because a caller can have at most callerLimit uploads in progress
func (l *uploadLimiter) Middleware(callerLimit int) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Every caller that passed authentication has a subject, so a request without one never went through it
			principal, ok := auth.PrincipalFromContext(r.Context())
			if !ok || principal.Subject == "" {
				errUnauthorized.WriteResponse(w, r)
				return
			}

			if !l.acquire(principal.Subject, callerLimit) {
				w.Header().Set("Retry-After", uploadRetryAfter)
				errTooManyUploads.WriteResponse(w, r)
				return
			}
			defer l.release(principal.Subject)

			next.ServeHTTP(w, r)
		})
	}
}

// Count an upload as in progress, reporting false when there's no room for it
func (l *uploadLimiter) acquire(subject string, callerLimit int) bool {
	l.lock.Lock()
	defer l.lock.Unlock()

	if l.total >= l.limit || l.callers[subject] >= callerLimit {
		return false
	}
	l.total++
	l.callers[subject]++
	return true
}

// Stop counting an upload that has ended
func (l *uploadLimiter) release(subject string) {
	l.lock.Lock()
	defer l.lock.Unlock()

	l.total--
	l.callers[subject]--

	// A caller with no uploads left is forgotten, so the map doesn't grow with every user who ever uploaded
	if l.callers[subject] == 0 {
		delete(l.callers, subject)
	}
}
