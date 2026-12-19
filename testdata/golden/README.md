# Golden vectors

`diff/` holds the 90 frozen `line-diff3-v1` vectors (44 diff cases, 46 merge cases)
copied unchanged from [CarterT27/scion](https://github.com/CarterT27/scion)
(`testdata/golden/diff/`, commit `e0ffadf9c755f1b99812df5beffcabdebcb38c19`).
They are licensed under the Apache License 2.0; see `LICENSE` in this directory.

The algorithm they pin down is described in scion's
`docs/contracts/line-diff3-v1.md`; `internal/merge` implements it and
`internal/merge/golden_test.go` checks every vector.

Format, one case per file, byte strings in lowercase hex:

- `diff_*.json`: `{name, kind: "diff", description, a_hex, b_hex, edits, hunks}`.
  `edits` is the normalized edit script (`{"op":"equal",a,b,len}`,
  `{"op":"delete",a,len}`, `{"op":"insert",b,len}`); `hunks` are
  `{base:[s,e], new:[s,e]}` half-open 0-based line ranges.
- `merge_*.json`: `{name, kind: "merge", description, base_hex, ours_hex,
  theirs_hex, result_hex | conflicts, markers_hex}`. `conflicts` lists
  `{base, ours, theirs}` half-open 0-based line ranges; `markers_hex` is the
  working-copy rendering with `<<<<<<< ours` / `||||||| base` / `=======` /
  `>>>>>>> theirs` markers.

Do not edit these files. If hum ever needs a different answer, add a new case
elsewhere and record the decision in `docs/DECISIONS.md`.
