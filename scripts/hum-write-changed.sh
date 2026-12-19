#!/usr/bin/env bash
# hum-write-changed.sh: write every changed file of a git clone into a hum draft.
#
# For a clone of a repo that hum exports to git (issue #58, step 1). Run it
# anywhere inside the clone, after opening the draft at the version the
# clone's HEAD came from, so hum's default base_blob (what the draft view
# holds) is the content the edit started from:
#
#   git pull
#   base=$(hum resolve-git hum "$(git rev-parse HEAD)" | jq -r '"\(.ref)@\(.seq)"')
#   export HUM_DRAFT=$(hum draft new "fix: ..." --paths /hum/internal/merge/ --base "$base" | jq -r .draft_id)
#   # edit, go build, go test, then:
#   scripts/hum-write-changed.sh --prefix /hum/ && hum submit
#
# What it writes, compared with HEAD (staged and unstaged alike; the
# working tree is what counts):
#   - modified, added and untracked files (.gitignore respected):
#       hum write <prefix><path> --from <file> --mode exec|file
#     --mode exec when the file has the executable bit, else --mode file,
#     so a dropped exec bit reaches hum too
#   - deleted files: hum rm <prefix><path>
#   - renames: hum rm of the old path, then hum write of the new one
#
# It writes nothing and exits 4 when the clone's HEAD may not be the base
# the draft was opened at:
#   - HEAD has commits its upstream does not have (git rev-list @{u}..HEAD)
#   - HUM_BASE_COMMIT / --base-commit is set and HEAD is another commit
#   - jq is installed, a draft is given, and the draft's base is not the
#     version that hum resolve-git gives for HEAD (skip with --no-draft-check)
#   - there is no upstream and no base commit to check against
# It also refuses (exit 2), before writing, symlinks, submodules, unmerged
# paths and files over the 1 MiB hum write sends inline.
#
# When jq is installed and a draft is given, it also refuses (exit 2),
# before writing, changed paths outside the draft's declared paths, and
# prints the hum draft scope --add that would let them in. This scope check
# runs on its own: also in --dry-run (which then still writes nothing) and
# with --no-draft-check. Paths are compared byte for byte, while hum stores
# names in NFC: a file name in NFD (as macOS may give it) can be refused
# as outside the scope although hum would accept it. Such a path is only
# refused, never lost; rename it to NFC or widen the scope.
#
# Options (environment variable in brackets):
#   --prefix P        hum path prefix for the clone's root, like /hum/ [HUM_PREFIX]
#   --draft ID        draft to write into [HUM_DRAFT]
#   --base-commit C   commit the draft was opened at [HUM_BASE_COMMIT]
#   --repo NAME       repo for hum resolve-git; default: first part of the prefix [HUM_REPO]
#   --no-draft-check  do not compare the draft's base with hum resolve-git HEAD
#                     (the scope check still runs)
#   -m MSG            revision message for every write
#   --dry-run         print the hum commands, write nothing; with a draft it
#                     still reads it (hum draft show) for the scope check,
#                     but does not compare the draft's base
#   -v                print hum's output for every command
#   -h, --help        this text
# HUM_BIN picks the hum binary (default: hum on PATH). Needs git and hum;
# jq only for the draft base and scope checks.
#
# Each file is one hum call and one draft revision. If a call fails the
# script stops, prints hum's error and says which changes went in; deleted
# paths already removed will make a re-run's hum rm fail, so check the
# draft (hum draft show) before running it again.

set -euo pipefail

prog=${0##*/}
hum=${HUM_BIN:-hum}
inline_limit=1048576

usage() { sed -n '2,/^set -euo/{/^set -euo/d;s/^# \{0,1\}//;s/^#$//;p;}' "$0"; }
die() { # die <exit code> <message...>
	local code=$1
	shift
	printf '%s: %s\n' "$prog" "$*" >&2
	exit "$code"
}

prefix=${HUM_PREFIX:-}
draft=${HUM_DRAFT:-}
base_commit=${HUM_BASE_COMMIT:-}
repo=${HUM_REPO:-}
draft_check=1
msg=
dry_run=0
verbose=0

need_arg() { [ "$#" -ge 2 ] || die 2 "$1 needs a value"; }
while [ "$#" -gt 0 ]; do
	case $1 in
	--prefix) need_arg "$@"; prefix=$2; shift 2 ;;
	--prefix=*) prefix=${1#*=}; shift ;;
	--draft) need_arg "$@"; draft=$2; shift 2 ;;
	--draft=*) draft=${1#*=}; shift ;;
	--base-commit) need_arg "$@"; base_commit=$2; shift 2 ;;
	--base-commit=*) base_commit=${1#*=}; shift ;;
	--repo) need_arg "$@"; repo=$2; shift 2 ;;
	--repo=*) repo=${1#*=}; shift ;;
	--no-draft-check) draft_check=0; shift ;;
	-m) need_arg "$@"; msg=$2; shift 2 ;;
	--dry-run) dry_run=1; shift ;;
	-v) verbose=1; shift ;;
	-h | --help) usage; exit 0 ;;
	*) die 2 "unknown argument $1 (see $prog --help)" ;;
	esac
done

[ -n "$prefix" ] || die 2 "no prefix: pass --prefix /<repo>/ or set HUM_PREFIX"
case $prefix in /*) ;; *) die 2 "prefix $prefix must be absolute, like /hum/" ;; esac
case $prefix in */) ;; *) prefix=$prefix/ ;; esac
if [ "$dry_run" = 0 ] && [ -z "$draft" ]; then
	die 2 "no draft: pass --draft <id> or set HUM_DRAFT"
fi
if [ -z "$repo" ]; then
	repo=${prefix#/}
	repo=${repo%%/*}
fi

top=$(git rev-parse --show-toplevel) || die 2 "not inside a git clone"
cd "$top"
head=$(git rev-parse --verify HEAD) || die 2 "the clone has no commit yet"

# The base check: HEAD must be what the draft was opened at.
checked=
if upstream=$(git rev-parse --abbrev-ref --symbolic-full-name '@{u}' 2>/dev/null); then
	ahead=$(git rev-list --count '@{u}..HEAD')
	if [ "$ahead" != 0 ]; then
		die 4 "HEAD has $ahead commit(s) that $upstream does not have; their base is not in hum. Move them to the working tree (git reset --soft $upstream) or open the draft elsewhere"
	fi
	checked="upstream $upstream"
fi
if [ -n "$base_commit" ]; then
	want=$(git rev-parse --verify --quiet "$base_commit^{commit}") || die 2 "base commit $base_commit is not a commit in this clone"
	if [ "$want" != "$head" ]; then
		die 4 "HEAD is $head but the draft was opened at $want (HUM_BASE_COMMIT); check out that commit or open a new draft at HEAD"
	fi
	checked="${checked:+$checked, }base commit ${want:0:12}"
fi
[ -n "$checked" ] || die 4 "no upstream and no HUM_BASE_COMMIT: cannot tell whether HEAD is the draft's base. Set HUM_BASE_COMMIT to the commit the draft was opened at"

if [ -n "$(git ls-files -u)" ]; then
	die 2 "the clone has unmerged paths; finish the git merge first"
fi

# The draft checks, both from hum draft show: the draft's base must be the
# version hum resolve-git gives for HEAD (not in --dry-run, off with
# --no-draft-check), and every changed path must be inside the draft's
# paths (the scope check, further down; runs whenever a draft is given).
scope=()
base_check=0
if [ "$dry_run" = 0 ] && [ "$draft_check" = 1 ]; then base_check=1; fi
if [ -n "$draft" ]; then
	if ! command -v jq >/dev/null 2>&1; then
		if [ "$base_check" = 1 ]; then
			printf '%s: jq not found; skipped both draft checks: comparing the draft base with hum resolve-git HEAD, and checking changed paths against the draft'"'"'s paths\n' "$prog" >&2
		else
			printf '%s: jq not found; skipped checking changed paths against the draft'"'"'s paths\n' "$prog" >&2
		fi
	else
		out=$("$hum" draft show "$draft") || { printf '%s\n' "$out" >&2; die 4 "cannot read draft $draft"; }
		while IFS= read -r sp; do
			[ -n "$sp" ] && scope+=("$sp")
		done < <(jq -r '.paths[]?' <<<"$out")
		if [ "$base_check" = 1 ]; then
			dref=$(jq -r '.base.ref' <<<"$out")
			dseq=$(jq -r '.base.seq' <<<"$out")
			dstate=$(jq -r '.state' <<<"$out")
			case $dstate in open | conflicted) ;; *) die 4 "draft $draft is $dstate, not open" ;; esac
			out=$("$hum" resolve-git "$repo" "$head") || {
				printf '%s\n' "$out" >&2
				die 4 "hum has no version for HEAD ${head:0:12} in repo $repo; pull the clone to an exported commit (or --no-draft-check)"
			}
			gref=$(jq -r '.ref' <<<"$out")
			gseq=$(jq -r '.seq' <<<"$out")
			if [ "$dref" != "$gref" ] || [ "$dseq" != "$gseq" ]; then
				die 4 "draft $draft is based on $dref@$dseq but HEAD ${head:0:12} is $gref@$gseq; open the draft with --base $gref@$gseq or check out the matching commit"
			fi
			checked="$checked, draft base $dref@$dseq"
		fi
	fi
fi

# Collect changed paths, NUL-separated so any file name is safe.
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
git diff --name-only -z --no-renames --no-ext-diff --ignore-submodules=dirty HEAD -- >"$tmp/tracked"
git ls-files --others --exclude-standard -z >"$tmp/untracked"

filemode=$(git config --bool core.fileMode || echo true)
is_exec() { # is_exec <path>: the mode git would record
	if [ "$filemode" = true ]; then
		[ -x "$1" ]
	else
		case $(git ls-files -s -- ":(literal)$1") in 100755*) return 0 ;; esac
		return 1
	fi
}

deletes=()
writes=()
modes=()
LC_ALL=C sort -zu "$tmp/tracked" "$tmp/untracked" >"$tmp/all"
while IFS= read -r -d '' p; do
	if [ -L "$p" ]; then
		die 2 "$p is a symlink; hum write cannot write symlinks yet"
	elif [ -d "$p" ]; then
		die 2 "$p is a submodule or directory; hum write cannot write it"
	elif [ -f "$p" ]; then
		size=$(($(wc -c <"$p")))
		if [ "$size" -gt "$inline_limit" ]; then
			die 2 "$p is $size bytes; hum write sends at most $inline_limit inline"
		fi
		writes+=("$p")
		if is_exec "$p"; then modes+=(exec); else modes+=(file); fi
	elif [ -e "$p" ]; then
		die 2 "$p is not a regular file"
	else
		deletes+=("$p")
	fi
done <"$tmp/all"

# Every path must be inside the draft's declared paths, or hum refuses it
# (OUT_OF_DRAFT_SCOPE) halfway through, after earlier files went in.
# in_scope compares raw bytes, but hum stores paths in NFC: an NFD file
# name (macOS) can be refused here although hum would take it. That only
# refuses a run, it never drops a change.
in_scope() { # in_scope <hum path>
	local sp
	for sp in "${scope[@]}"; do
		case $sp in
		*/) case $1 in "$sp"*) return 0 ;; esac ;;
		*) [ "$1" = "$sp" ] && return 0 ;;
		esac
	done
	return 1
}
if [ "${#scope[@]}" -gt 0 ]; then
	outside=()
	for p in ${deletes[@]+"${deletes[@]}"} ${writes[@]+"${writes[@]}"}; do
		in_scope "$prefix$p" || outside+=("$prefix$p")
	done
	if [ "${#outside[@]}" -gt 0 ]; then
		dirs=$(printf '%s\n' "${outside[@]}" | sed 's|[^/]*$||' | LC_ALL=C sort -u | paste -sd, -)
		die 2 "${#outside[@]} changed path(s) are outside draft $draft's paths (${scope[*]}), first ${outside[0]}; nothing written. Widen it: hum draft scope $draft --add $dirs"
	fi
	checked="${checked:+$checked, }draft scope"
fi

total=$((${#deletes[@]} + ${#writes[@]}))
if [ "$total" = 0 ]; then
	printf 'nothing changed since %s (checked: %s)\n' "${head:0:12}" "$checked"
	exit 0
fi

done_n=0
summary() {
	printf '%s: %d of %d change(s) written to %s; the rest were not\n' "$prog" "$done_n" "$total" "$draft" >&2
}
run_hum() { # run_hum <args...>: one hum call, or its echo in --dry-run
	if [ "$dry_run" = 1 ]; then
		printf '%q ' "$hum" "$@"
		printf '\n'
		return 0
	fi
	local out rc=0
	out=$("$hum" "$@") || rc=$?
	if [ "$rc" != 0 ]; then
		printf '%s\n' "$out" >&2
		summary
		exit "$rc"
	fi
	if [ "$verbose" = 1 ]; then printf '%s\n' "$out"; fi
	return 0
}

draft_args=()
[ -n "$draft" ] && draft_args=(--draft "$draft")
msg_args=()
[ -n "$msg" ] && msg_args=(-m "$msg")

for p in ${deletes[@]+"${deletes[@]}"}; do
	run_hum rm ${draft_args[@]+"${draft_args[@]}"} ${msg_args[@]+"${msg_args[@]}"} -- "$prefix$p"
	done_n=$((done_n + 1))
done
for i in ${writes[@]+"${!writes[@]}"}; do
	p=${writes[$i]}
	run_hum write ${draft_args[@]+"${draft_args[@]}"} ${msg_args[@]+"${msg_args[@]}"} \
		--from "$top/$p" --mode "${modes[$i]}" -- "$prefix$p"
	done_n=$((done_n + 1))
done

if [ "$dry_run" = 1 ]; then
	printf 'dry run: would write %d and remove %d under %s (checked: %s)\n' "${#writes[@]}" "${#deletes[@]}" "$prefix" "$checked"
else
	printf 'wrote %d and removed %d under %s into %s (checked: %s)\n' "${#writes[@]}" "${#deletes[@]}" "$prefix" "$draft" "$checked"
fi
