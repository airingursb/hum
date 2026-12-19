package events

import (
	"slices"
	"strings"
)

// Matches reports whether ev passes h's type and prefix filters (15.4 step 2).
// Permission filtering by the hook's key is separate (Access).
//
//   - Types empty = every type.
//   - Prefixes empty = every path. A prefix ending in "/" is a directory and
//     covers everything below it; any other prefix names exactly one file.
//     This is the rule key scopes use (auth.Covers, 13.3), so a hook's filter
//     and its key's scope read a prefix the same way.
//   - With outbox.paths set, the event matches when any touched path is under
//     a hook prefix. Without paths, it matches when a touched directory
//     (outbox.prefixes) and a hook prefix overlap either way.
//   - An event that touches no paths at all matches every prefix filter.
func Matches(h Webhook, ev OutboxEvent) bool {
	if len(h.Types) > 0 && !slices.Contains(h.Types, ev.Type) {
		return false
	}
	if len(h.Prefixes) == 0 {
		return true
	}
	if len(ev.Paths) > 0 {
		for _, p := range ev.Paths {
			for _, pre := range h.Prefixes {
				if under(p, pre) {
					return true
				}
			}
		}
		return false
	}
	if len(ev.Prefixes) > 0 {
		for _, dir := range ev.Prefixes {
			for _, pre := range h.Prefixes {
				if under(dir, pre) || under(pre, dir) {
					return true
				}
			}
		}
		return false
	}
	return true
}

// under reports whether prefix covers path, as auth.Covers does: a
// directory prefix (ending in "/") covers path when path starts with it, a
// file prefix only when path is that file.
func under(path, prefix string) bool {
	if strings.HasSuffix(prefix, "/") {
		return strings.HasPrefix(path, prefix)
	}
	return path == prefix
}
