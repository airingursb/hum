// Wire types for the parts of api/openapi.yaml the UI reads. Field names
// match the spec exactly. Enums are open (clients must accept unknown
// values), so they are typed as known literals | string.

export type Sha256 = string;
export type Principal = string;
export type Op = 'read' | 'write' | 'merge' | 'admin' | 'issue' | 'review' | 'attest' | 'act_for' | (string & {});
export type DraftState =
  | 'open'
  | 'in_review'
  | 'mergeable'
  | 'conflicted'
  | 'merged'
  | 'abandoned'
  | 'expired'
  | 'folded'
  | (string & {});
export type FileOp = 'add' | 'modify' | 'delete' | 'chmod' | (string & {});
export type Take = 'draft' | 'target' | 'content' | (string & {});

export interface ApiErrorBody {
  code: string;
  message: string;
  next: string[];
  details: Record<string, unknown>;
  request_id?: string;
  retryable?: boolean;
}

export interface Key {
  key_id: string;
  name?: string | null;
  kind: string;
  principal: Principal;
  author_name?: string;
  author_email?: string;
  paths: string[];
  ops: Op[];
  can_merge?: boolean;
  issued_by?: Principal;
  agent_session?: string | null;
  agent_runtime?: string | null;
  agent_model?: string | null;
  ticket?: string | null;
  max_level?: number;
  expires_at?: string | null;
  revoked_at?: string | null;
  last_used_at?: string | null;
  created_at: string;
}

export interface Repo {
  name: string;
  prefix: string;
  mode: string;
  remote_url?: string | null;
  export_remote?: string | null;
  legacy_ref?: string | null;
  cutover_seq?: number | null;
  last_exported_seq?: number | null;
  created_at: string;
}

export interface RepoList {
  repos: Repo[];
}

export interface Ref {
  name: string;
  kind: string;
  head_seq: number;
  head_hash: Sha256;
  frozen: boolean;
  frozen_reason?: string | null;
  created_at?: string;
}

export interface RefList {
  refs: Ref[];
}

export interface Provenance {
  author: Principal;
  author_name?: string;
  author_email?: string;
  on_behalf_of?: string | null;
  actor_kind?: string;
  key_id?: string | null;
  agent_session?: string | null;
  agent_runtime?: string | null;
  agent_model?: string | null;
  ticket?: string | null;
  labels?: Record<string, string>;
}

export interface TreeEntry {
  name: string;
  type: 'file' | 'dir' | 'symlink' | 'gitlink' | (string & {});
  mode?: string;
  blob?: Sha256;
  size?: number;
  children?: TreeEntry[];
  pruned?: boolean;
  level?: number;
}

export interface TreeResponse {
  ref: string;
  seq: number;
  draft_rev?: number | null;
  path: string;
  entries: TreeEntry[];
  next_cursor: string | null;
}

export interface PrunedRange {
  from: string;
  to: string;
  changes: number;
  first_at?: string;
  last_at?: string;
}

export interface VersionPrunedDetails {
  path: string;
  version: string;
  pruned?: PrunedRange;
  oldest_kept?: string;
  rule?: { repo: string; pattern: string; keep_versions?: number | null; keep_days?: number | null };
}

export interface ActiveChange {
  path: string;
  draft_id: string;
  title?: string | null;
  owner: Principal;
  agent_session?: string | null;
  ticket?: string | null;
  rev?: number;
  state?: DraftState;
  how: 'modified' | 'declared' | (string & {});
  scope?: string | null;
  last_active_at: string;
  expires_at: string;
}

export interface ActiveChangesResponse {
  items: ActiveChange[];
}

export interface FileResponse {
  path: string;
  exists: boolean;
  blob?: Sha256;
  mode?: string;
  size?: number;
  is_text?: boolean;
  total_lines?: number | null;
  content?: string;
  content_b64?: string;
  download_url?: string;
  truncated?: boolean;
  pruned?: VersionPrunedDetails;
  level?: number;
  ref: string;
  seq: number;
  draft_rev?: number | null;
  active_changes?: ActiveChange[];
}

export interface DiffEntry {
  path: string;
  op: FileOp;
  old_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  old_mode?: string | null;
  new_mode?: string | null;
  unified?: string;
  pruned?: boolean;
}

export interface DiffResponse {
  from: string;
  to: string;
  entries: DiffEntry[];
}

export interface ChangesetFile {
  path: string;
  op: FileOp;
  old_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  merge_kind?: string;
}

export interface Changeset {
  ref: string;
  seq: number;
  hash: Sha256;
  parent_hash: Sha256;
  kind: string;
  message: string;
  by: Provenance;
  draft_id?: string | null;
  draft_rev?: number | null;
  auto_merged_files?: number;
  file_count: number;
  files: ChangesetFile[];
  git_commits?: string[];
  created_at: string;
}

export interface HiddenChangeset {
  hidden: true;
  ref: string;
  seq: number;
  created_at: string;
}

export interface HistoryEntry {
  kind: 'change' | 'pruned' | (string & {});
  pruned?: PrunedRange;
  ref: string;
  seq?: number;
  op?: FileOp;
  old_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  message?: string;
  draft_id?: string | null;
  draft_rev?: number | null;
  by?: Provenance;
  created_at?: string;
}

export interface HistoryResponse {
  path: string;
  entries: HistoryEntry[];
  next_cursor: string | null;
}

export interface DraftBase {
  ref: string;
  seq: number;
  requested: string;
  stacked_on?: string | null;
  stacked_on_rev?: number | null;
}

export interface DraftFile {
  path: string;
  op: FileOp;
  base_blob?: Sha256 | null;
  new_blob?: Sha256 | null;
  mode?: string;
  rev: number;
}

export interface Draft {
  draft_id: string;
  ref: string;
  state: DraftState;
  rev: number;
  base: DraftBase;
  title: string | null;
  ticket?: string | null;
  owner: Principal;
  by?: Provenance;
  paths: string[];
  files?: DraftFile[];
  conflicts: number;
  merged_seq?: number | null;
  merged_unchanged?: boolean;
  last_active_at?: string;
  expires_at: string;
  closed_at?: string | null;
  restore_until?: string | null;
  created_at: string;
  updated_at: string;
}

export interface DraftList {
  drafts: Draft[];
  next_cursor: string | null;
}

export interface LineRange {
  from: number;
  to: number;
}

export interface Hunk {
  base_lines: LineRange;
  target_lines: LineRange;
  draft_lines: LineRange;
  base?: string;
  target?: string;
  draft?: string;
  truncated?: boolean;
}

export interface TargetChange {
  seq: number;
  author: Principal;
  agent_session?: string | null;
  draft_id?: string | null;
  ticket?: string | null;
}

export interface Conflict {
  path: string;
  kind: string;
  strategy?: string;
  base?: Sha256 | null;
  target?: Sha256 | null;
  draft?: Sha256 | null;
  target_changes?: TargetChange[];
  hunks?: Hunk[];
  other_path?: string;
  resolve: Take[];
}

export interface ConflictDetails {
  draft_id: string;
  rev: number;
  base_seq?: number;
  against: string;
  conflicts: Conflict[];
}

export interface UploadProbe {
  path: string;
  sha256: Sha256;
  size: number;
}

export interface UploadCheckResponse {
  items: { path: string; sha256: Sha256; need: boolean }[];
}

export interface Resolution {
  path: string;
  take: Take;
  content_b64?: string;
  new_blob?: Sha256;
}

export interface RevisionResult {
  draft_id: string;
  rev: number;
  state: DraftState;
  base_seq?: number;
}

export interface MergeResponse {
  merged: true;
  unchanged: boolean;
  ref: string;
  seq: number;
  changeset_hash: Sha256 | null;
  dropped?: string[];
  attempts: number;
}
