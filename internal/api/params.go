package api

import (
	"encoding/base64"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/core"
)

func required(q url.Values, name string) (string, error) {
	v := q.Get(name)
	if v == "" {
		return "", badArg("query parameter " + name + " is required")
	}
	return v, nil
}

// refParam is the version to read; "main" when absent (openapi Ref default).
func refParam(q url.Values, name string) string {
	if v := q.Get(name); v != "" {
		return v
	}
	return "main"
}

func boolParam(q url.Values, name string, def bool) (bool, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, badArg("query parameter " + name + " must be true or false")
	}
	return b, nil
}

func intParam(q url.Values, name string, def, min, max int) (int, error) {
	v := q.Get(name)
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < min || n > max {
		return 0, badArg(fmt.Sprintf("query parameter %s must be an integer from %d to %d", name, min, max))
	}
	return n, nil
}

func pageParams(q url.Values) (core.Page, error) {
	limit, err := intParam(q, "limit", core.DefaultPageLimit, 1, core.MaxPageLimit)
	if err != nil {
		return core.Page{}, err
	}
	return core.Page{Cursor: q.Get("cursor"), Limit: limit}, nil
}

// parseLines parses a LineSpec ("10-40,80-"; 1-based, inclusive, "N-" to
// the end of the file, D17) into ranges with To = 0 meaning end of file.
func parseLines(spec string) ([]core.LineRange, error) {
	if spec == "" {
		return nil, nil
	}
	bad := badArg(fmt.Sprintf("lines %q must look like 10-40,80- (1-based, inclusive)", spec))
	var out []core.LineRange
	for _, part := range strings.Split(spec, ",") {
		a, b, ok := strings.Cut(part, "-")
		if !ok || a == "" {
			return nil, bad
		}
		from, err := strconv.Atoi(a)
		if err != nil || from < 1 {
			return nil, bad
		}
		to := 0
		if b != "" {
			to, err = strconv.Atoi(b)
			if err != nil || to < from {
				return nil, bad
			}
		}
		out = append(out, core.LineRange{From: from, To: to})
	}
	return out, nil
}

func optHash(field string, s *string) (*core.Hash, error) {
	if s == nil {
		return nil, nil
	}
	h, err := parseHash(*s)
	if err != nil {
		return nil, badArg(field + ": " + err.Error())
	}
	return &h, nil
}

// decodeContent decodes content_b64 (standard base64) and enforces the
// inline limit (TOO_LARGE, 9.4, D13).
func decodeContent(field string, s *string) ([]byte, error) {
	if s == nil {
		return nil, nil
	}
	if base64.StdEncoding.DecodedLen(len(*s)) > core.InlineContentLimit+3 {
		return nil, tooLarge(field+" is over the 1 MB inline limit; upload it and use new_blob", core.InlineContentLimit, int64(base64.StdEncoding.DecodedLen(len(*s))))
	}
	b, err := base64.StdEncoding.DecodeString(*s)
	if err != nil {
		return nil, badArg(field + " is not valid base64")
	}
	if len(b) > core.InlineContentLimit {
		return nil, tooLarge(field+" is over the 1 MB inline limit; upload it and use new_blob", core.InlineContentLimit, int64(len(b)))
	}
	if b == nil {
		b = []byte{} // present but empty = an empty file, not "no content"
	}
	return b, nil
}

func tooLarge(msg string, limit, actual int64) error {
	return &core.Error{Code: apierr.TooLarge, Message: msg, Details: map[string]any{"limit": limit, "actual": actual}}
}

type wireCopyFrom struct {
	Path    string `json:"path"`
	Version string `json:"version"`
}

func toCopySource(field string, c *wireCopyFrom) (*core.CopySource, error) {
	if c == nil {
		return nil, nil
	}
	if c.Path == "" || c.Version == "" {
		return nil, badArg(field + " needs path and version")
	}
	return &core.CopySource{Path: c.Path, Version: c.Version}, nil
}

// setVersionHeaders sets X-Hum-Seq / X-Hum-Draft-Rev when a moving name was
// read (9.1): "main" -> X-Hum-Seq, "draft/d_..." -> X-Hum-Draft-Rev.
func setVersionHeaders(w http.ResponseWriter, v core.ResolvedVersion) {
	switch v.Kind {
	case core.VersionRefHead:
		w.Header().Set("X-Hum-Seq", strconv.FormatInt(v.Seq, 10))
	case core.VersionDraft:
		w.Header().Set("X-Hum-Draft-Rev", strconv.Itoa(v.DraftRev))
	}
}
