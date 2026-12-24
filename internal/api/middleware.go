package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/auth"
	"github.com/airingursb/hum/internal/core"
)

type ctxKey int

const requestIDKey ctxKey = 1

func requestID(ctx context.Context) string {
	s, _ := ctx.Value(requestIDKey).(string)
	return s
}

// validRequestID accepts a client-supplied X-Request-Id of 1-128 characters
// from a conservative set, so it is safe to echo and log.
func validRequestID(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '-' || c == '_' || c == '.' || c == ':':
		default:
			return false
		}
	}
	return true
}

func (s *Server) newRequestID() string {
	u, err := auth.NewULID(s.now(), s.rand)
	if err != nil {
		return "req_unknown"
	}
	return "req_" + u
}

// trackingWriter remembers whether the response was started, so the panic
// recoverer knows if it can still write an error.
type trackingWriter struct {
	http.ResponseWriter
	wrote bool
}

func (t *trackingWriter) WriteHeader(code int) {
	t.wrote = true
	t.ResponseWriter.WriteHeader(code)
}

func (t *trackingWriter) Write(b []byte) (int, error) {
	t.wrote = true
	return t.ResponseWriter.Write(b)
}

func (t *trackingWriter) Unwrap() http.ResponseWriter { return t.ResponseWriter }

// base adds X-Request-Id and Hum-Server-Version to every response (9.1) and
// turns panics into 500 INTERNAL.
func (s *Server) base(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := r.Header.Get("X-Request-Id")
		if !validRequestID(id) {
			id = s.newRequestID()
		}
		w.Header().Set("X-Request-Id", id)
		w.Header().Set("Hum-Server-Version", s.version)
		r = r.WithContext(context.WithValue(r.Context(), requestIDKey, id))
		tw := &trackingWriter{ResponseWriter: w}
		defer func() {
			v := recover()
			if v == nil {
				return
			}
			if err, ok := v.(error); ok && errors.Is(err, http.ErrAbortHandler) {
				panic(v)
			}
			mask := s.newLogMask(r).masker()
			s.log.Error("panic serving request", "request_id", id, "method", r.Method, "path", mask(r.URL.Path), "panic", maskValue(mask, v))
			if !tw.wrote {
				writeError(tw, &core.Error{Code: apierr.Internal, Message: "internal error"}, errorContext{requestID: id})
			}
		}()
		next.ServeHTTP(tw, r)
	})
}
