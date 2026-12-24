package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// repoName accepts a repo as "hum", "/hum" or "/hum/".
func repoName(cmd, v string) (string, error) {
	n := strings.Trim(v, "/")
	if n == "" || strings.Contains(n, "/") {
		return "", usagef(cmd, "want a repo name like hum or /hum/, got %q", v)
	}
	return n, nil
}

// repo create: POST /repos (admin).
func (a *app) repoCreate(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	exportRemote := fs.String("export-remote", "", "git remote that hum export-git pushes to")
	exportMaxLevel := fs.String("export-max-level", "", "highest confidentiality level a git export of the repo may contain: a level id or name (GET /levels); default the deployment's default level")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum repo create takes one name, like hum repo create hum")
	}
	name, err := repoName(cmd, pos[0])
	if err != nil {
		return err
	}
	levelID, levelIsID, err := parseLevelArg(cmd, "--export-max-level", *exportMaxLevel)
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	req := client.CreateRepoRequest{Name: name, ExportRemote: *exportRemote}
	var levels *client.LevelList
	switch {
	case levelIsID:
		req.ExportMaxLevel = &levelID
	case *exportMaxLevel != "":
		// A name: GET /levels maps it to the id POST /repos takes.
		if levels, err = c.Levels(ctx); err != nil {
			return err
		}
		id, err := levels.Lookup(*exportMaxLevel)
		if err != nil {
			return usagef(cmd, "--export-max-level: %v", err)
		}
		req.ExportMaxLevel = &id
	}
	r, err := c.CreateRepo(ctx, req, g.idemKey)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(r.Raw)
	}
	fmt.Fprintf(a.stdout, "created repo %s at %s\n", r.Name, r.Prefix)
	if r.ExportMaxLevel != nil {
		if levels == nil {
			levels = a.levelNames(ctx, c)
		}
		fmt.Fprintf(a.stdout, "export_max_level: %s\n", levelText(levels, r.ExportMaxLevel))
	}
	fmt.Fprintf(a.stdout, "next: hum draft new <title> --paths %s\n", r.Prefix)
	fmt.Fprintf(a.stdout, "  or: hum import-git <git url> --to %s --wait\n", r.Prefix)
	return nil
}

// repo list: GET /repos.
func (a *app) repoList(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 0 {
		return usagef(cmd, "hum repo list takes no arguments")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	rl, err := c.ListRepos(ctx)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(rl.Raw)
	}
	// Level names for EXPORT MAX LEVEL, read only when a repo has one; an
	// empty cell is the deployment default.
	var levels *client.LevelList
	for _, r := range rl.Repos {
		if r.ExportMaxLevel != nil {
			levels = a.levelNames(ctx, c)
			break
		}
	}
	tw := tabwriter.NewWriter(a.stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "NAME\tPREFIX\tMODE\tEXPORT REMOTE\tLAST EXPORT\tEXPORT MAX LEVEL")
	for _, r := range rl.Repos {
		last := ""
		if r.LastExportedSeq != nil {
			last = fmt.Sprintf("main@%d", *r.LastExportedSeq)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", r.Name, r.Prefix, r.Mode, deref(r.ExportRemote), last,
			levelText(levels, r.ExportMaxLevel))
	}
	_ = tw.Flush()
	return nil
}

// retention show: GET /retention.
func (a *app) retentionShow(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	ref := fs.String("ref", "", "version whose rule set applies; default main")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum retention show takes one path")
	}
	path, err := absPath(cmd, pos[0])
	if err != nil {
		return err
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	ri, err := c.Retention(ctx, path, *ref)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(ri.Raw)
	}
	if ri.Keep != "limited" || ri.Rule == nil {
		fmt.Fprintf(a.stdout, "%s: every version is kept (no retention rule)\n", ri.Path)
		return nil
	}
	var keep []string
	if ri.Rule.KeepVersions != nil {
		keep = append(keep, fmt.Sprintf("the last %d versions", *ri.Rule.KeepVersions))
	}
	if ri.Rule.KeepDays != nil {
		keep = append(keep, fmt.Sprintf("%d days", *ri.Rule.KeepDays))
	}
	fmt.Fprintf(a.stdout, "%s: keeps %s\n", ri.Path, strings.Join(keep, " and "))
	fmt.Fprintf(a.stdout, "rule:        %s in %s.hum/merge.yaml", ri.Rule.Pattern, ri.Repo)
	if ri.RuleSetSeq != nil {
		fmt.Fprintf(a.stdout, " (since main@%d)", *ri.RuleSetSeq)
	}
	fmt.Fprintln(a.stdout)
	if ri.Rule.Export != "" {
		fmt.Fprintf(a.stdout, "git export:  %s\n", ri.Rule.Export)
	}
	fmt.Fprintf(a.stdout, "oldest kept: %s\n", ri.OldestKept)
	if ri.PrunedChanges != nil && *ri.PrunedChanges > 0 {
		fmt.Fprintf(a.stdout, "pruned:      %d changes in %d ranges (hum log %s --expand)\n", *ri.PrunedChanges, deref0(ri.PrunedRanges), ri.Path)
	}
	return nil
}

func deref0(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// resolve-git: GET /resolve. "hum resolve-git <repo> <sha>", or
// "hum resolve-git <sha>" with --repo, or with the one repo the key can see.
func (a *app) resolveGit(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	repoFlag := fs.String("repo", "", "repo the commit was imported into or exported from")
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	var repo, sha string
	switch {
	case len(pos) == 2 && *repoFlag == "":
		repo, sha = pos[0], pos[1]
	case len(pos) == 1:
		repo, sha = *repoFlag, pos[0]
	default:
		return usagef(cmd, "hum resolve-git takes [<repo>] <git sha>, like hum resolve-git hum 3f9a2c1")
	}
	sha = strings.ToLower(strings.TrimPrefix(sha, "git:"))
	if len(sha) < 7 || len(sha) > 40 || strings.Trim(sha, "0123456789abcdef") != "" {
		return usagef(cmd, "git sha must be 7 to 40 hex characters, got %q", sha)
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if repo == "" {
		rl, err := c.ListRepos(ctx)
		if err != nil {
			return err
		}
		if len(rl.Repos) != 1 {
			return localError(apierr.InvalidArgument, fmt.Sprintf("your key sees %d repos; say which one", len(rl.Repos)),
				"hum repo list", "hum resolve-git <repo> "+sha)
		}
		repo = rl.Repos[0].Name
	}
	if repo, err = repoName(cmd, repo); err != nil {
		return err
	}
	res, err := c.ResolveGit(ctx, repo, sha)
	if err != nil {
		return err
	}
	if !g.human {
		return a.emit(res.Raw)
	}
	fmt.Fprintf(a.stdout, "git %s in %s is %s@%d (%s)\n", res.Git, res.Repo, res.Ref, res.Seq, res.Relation)
	fmt.Fprintf(a.stdout, "next: hum show %s@%d\n", res.Ref, res.Seq)
	return nil
}

// importGit: POST /imports, then with --wait GET /imports/{id} until the
// job ends. --job reads (and with --wait follows) a job started before.
func (a *app) importGit(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	to := fs.String("to", "", "repo to import into, like /hum/ (it must exist and be empty)")
	branch := fs.String("branch", "", "branch to import; default the source's default branch")
	asDraft := fs.Bool("as-draft", false, "turn a branch into a draft (not supported yet)")
	jf := jobFlags(fs)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if *asDraft {
		return localError(apierr.InvalidArgument, "--as-draft is not supported yet (10.1: after v0.1)",
			"hum import-git <git url> --to /<repo>/")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if *jf.job != "" {
		if len(pos) != 0 || *to != "" || *branch != "" {
			return usagef(cmd, "--job reads a job; give no source, --to or --branch with it")
		}
		return a.followJob(ctx, cmd, c, g, "import", *jf.job, jf)
	}
	if len(pos) != 1 || *to == "" {
		return usagef(cmd, "hum import-git takes <git url or server path> --to /<repo>/")
	}
	repo, err := repoName(cmd, *to)
	if err != nil {
		return err
	}
	j, err := c.StartImport(ctx, client.StartImportRequest{Repo: repo, RemoteURL: pos[0], Branch: *branch}, g.idemKey)
	if err != nil {
		return err
	}
	return a.jobStarted(ctx, cmd, c, g, j, jf)
}

// exportGit: POST /exports, then with --wait GET /exports/{id}.
func (a *app) exportGit(ctx context.Context, cmd string, args []string) error {
	fs, g := a.flags(cmd)
	push := fs.String("push", "", "git remote to push to; default the repo's export remote")
	noPush := fs.Bool("no-push", false, "export without pushing")
	bundle := fs.String("bundle", "", "write a git bundle (not supported yet)")
	jf := jobFlags(fs)
	pos, err := parse(fs, cmd, args)
	if err != nil {
		return err
	}
	if *bundle != "" {
		return localError(apierr.InvalidArgument, "--bundle is not supported yet (10.1: after v0.1)", "hum export-git /<repo>/ --push <remote>")
	}
	c, err := a.client(g)
	if err != nil {
		return err
	}
	if *jf.job != "" {
		if len(pos) != 0 || *push != "" || *noPush {
			return usagef(cmd, "--job reads a job; give no repo, --push or --no-push with it")
		}
		return a.followJob(ctx, cmd, c, g, "export", *jf.job, jf)
	}
	if len(pos) != 1 {
		return usagef(cmd, "hum export-git takes one repo, like hum export-git /hum/ --push <remote>")
	}
	if *noPush && *push != "" {
		return usagef(cmd, "--push and --no-push do not go together")
	}
	repo, err := repoName(cmd, pos[0])
	if err != nil {
		return err
	}
	req := client.StartExportRequest{Repo: repo, Remote: *push}
	if *noPush {
		f := false
		req.Push = &f
	}
	j, err := c.StartExport(ctx, req, g.idemKey)
	if err != nil {
		return err
	}
	return a.jobStarted(ctx, cmd, c, g, j, jf)
}

type jobOpts struct {
	job     *string
	wait    *bool
	poll    *time.Duration
	timeout *time.Duration
}

func jobFlags(fs *flag.FlagSet) jobOpts {
	return jobOpts{
		job:     fs.String("job", "", "read this job (j_...) instead of starting one"),
		wait:    fs.Bool("wait", false, "wait until the job ends and print its result"),
		poll:    fs.Duration("poll", 2*time.Second, "with --wait: time between reads"),
		timeout: fs.Duration("timeout", time.Hour, "with --wait: give up after this long (the job keeps running)"),
	}
}

func (a *app) jobStarted(ctx context.Context, cmd string, c *client.Client, g *globals, j *client.Job, jf jobOpts) error {
	if *jf.wait {
		return a.followJob(ctx, cmd, c, g, j.Kind, j.JobID, jf)
	}
	if !g.human {
		return a.emit(j.Raw)
	}
	fmt.Fprintf(a.stdout, "%s job %s for %s: %s\n", j.Kind, j.JobID, j.Repo, j.State)
	fmt.Fprintf(a.stdout, "next: hum %s-git --job %s --wait\n", j.Kind, j.JobID)
	return nil
}

// followJob reads a job, and with --wait keeps reading it until it ends. A
// failed job is printed as its error, with the job in details, and exits by
// that error's code.
func (a *app) followJob(ctx context.Context, cmd string, c *client.Client, g *globals, kind, id string, jf jobOpts) error {
	if *jf.poll <= 0 {
		return usagef(cmd, "--poll must be positive")
	}
	deadline := a.now().Add(*jf.timeout)
	for {
		j, err := c.GetJob(ctx, kind, id)
		if err != nil {
			return err
		}
		if j.State == "failed" {
			return jobFailed(j)
		}
		if j.Done() || !*jf.wait {
			if !g.human {
				return a.emit(j.Raw)
			}
			a.printJob(j)
			return nil
		}
		if *jf.timeout > 0 && !a.now().Before(deadline) {
			return localError(apierr.Unavailable, fmt.Sprintf("%s job %s is still %s after %s; it keeps running", kind, id, j.State, *jf.timeout),
				fmt.Sprintf("hum %s-git --job %s --wait", kind, id))
		}
		if g.human {
			fmt.Fprintf(a.stderr, "%s job %s: %s %s\n", kind, id, j.State, strings.TrimSpace(string(j.Progress)))
		}
		if err := a.sleep(ctx, *jf.poll); err != nil {
			return localError(apierr.Unavailable, "stopped waiting: "+err.Error(), fmt.Sprintf("hum %s-git --job %s --wait", kind, id))
		}
	}
}

func jobFailed(j *client.Job) error {
	e := &client.Error{Code: apierr.Internal, Message: j.Kind + " job " + j.JobID + " failed", Local: true}
	if j.Error != nil {
		e.Code, e.Message, e.Next = apierr.Code(j.Error.Code), j.Kind+" job "+j.JobID+" failed: "+j.Error.Message, j.Error.Next
		e.Retryable = j.Error.Retryable
	}
	e.Next = append(append([]string{}, e.Next...), fmt.Sprintf("hum %s-git --job %s", j.Kind, j.JobID))
	e.Details, _ = json.Marshal(map[string]json.RawMessage{"job": j.Raw})
	return e
}

func (a *app) printJob(j *client.Job) {
	fmt.Fprintf(a.stdout, "%s job %s for %s: %s\n", j.Kind, j.JobID, j.Repo, j.State)
	if len(j.Progress) > 0 && string(j.Progress) != "null" {
		fmt.Fprintf(a.stdout, "progress: %s\n", strings.TrimSpace(string(j.Progress)))
	}
	if len(j.Result) > 0 && string(j.Result) != "null" {
		fmt.Fprintf(a.stdout, "result:   %s\n", strings.TrimSpace(string(j.Result)))
	}
	if !j.Done() {
		fmt.Fprintf(a.stdout, "next: hum %s-git --job %s --wait\n", j.Kind, j.JobID)
	} else if j.Kind == "import" {
		fmt.Fprintf(a.stdout, "next: hum ls /%s/\n", j.Repo)
	}
}
