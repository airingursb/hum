package main

import (
	"context"
	"encoding/base64"
	"fmt"
	"strings"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
)

// remoteEntry is one file of a listing at a version.
type remoteEntry struct {
	Abs  string
	Blob string
	Mode string // file, exec, symlink, gitlink
	Size int64
}

// listFiles lists every file under prefix (ending in "/") at version,
// walking one directory at a time and following cursors (GET /tree). The
// first answer pins the version: it returns the line and seq it read.
func listFiles(ctx context.Context, c *client.Client, prefix, version string) (line string, seq int64, files []remoteEntry, err error) {
	dirs := []string{prefix}
	for len(dirs) > 0 {
		dir := dirs[0]
		dirs = dirs[1:]
		req := client.TreeRequest{Path: dir, Ref: version, Limit: 1000}
		for {
			page, err := c.Tree(ctx, req)
			if err != nil {
				return "", 0, nil, err
			}
			if line == "" {
				if strings.HasPrefix(page.Ref, "draft/") || page.DraftRev != nil {
					return "", 0, nil, localError(apierr.InvalidArgument,
						"a workspace is checked out from a line (main@N), not from a draft", "hum checkout "+prefix+" --ref main")
				}
				line, seq = page.Ref, page.Seq
				version = fmt.Sprintf("%s@%d", line, seq)
				req.Ref = version
			}
			for _, e := range page.Entries {
				switch e.Type {
				case "dir":
					dirs = append(dirs, dir+e.Name+"/")
				default:
					mode := e.Mode
					if mode == "" {
						mode = e.Type
					}
					files = append(files, remoteEntry{Abs: dir + e.Name, Blob: e.Blob, Mode: mode, Size: e.Size})
				}
			}
			if page.NextCursor == nil || *page.NextCursor == "" {
				break
			}
			req.Cursor = *page.NextCursor
		}
	}
	return line, seq, files, nil
}

// fetched is one file's content at a version.
type fetched struct {
	exists bool
	blob   string
	mode   string
	data   []byte
}

// batchBudget caps the inline content one batchGet asks for; files over
// 1 MB come as download links and do not count.
const batchBudget = 8 << 20

// fetchFiles reads paths at version (POST /files:batchGet, 100 at a time,
// download links for files over 1 MB) and checks every content against its
// blob. sizes, when known, keep each batch's inline content small.
func fetchFiles(ctx context.Context, c *client.Client, version string, paths []string, sizes map[string]int64) (map[string]fetched, error) {
	out := make(map[string]fetched, len(paths))
	noHints := false
	for len(paths) > 0 {
		n, budget := 0, int64(0)
		for n < len(paths) && n < 100 {
			sz := sizes[paths[n]]
			if sz > client.InlineContentLimit {
				sz = 0
			}
			if n > 0 && budget+sz > batchBudget {
				break
			}
			budget += sz
			n++
		}
		req := client.BatchGetRequest{Ref: version, Hints: &noHints}
		for _, p := range paths[:n] {
			req.Files = append(req.Files, client.BatchFile{Path: p})
		}
		paths = paths[n:]
		res, err := c.BatchGetFiles(ctx, req)
		if err != nil {
			return nil, err
		}
		for _, f := range res.Files {
			if !f.Exists {
				out[f.Path] = fetched{}
				continue
			}
			if f.Error != "" {
				return nil, localError(apierr.VersionPruned, fmt.Sprintf("%s at %s: %s", f.Path, version, f.Error))
			}
			var data []byte
			switch {
			case f.Content != nil:
				data = []byte(*f.Content)
			case f.ContentB64 != nil:
				if data, err = base64.StdEncoding.DecodeString(*f.ContentB64); err != nil {
					return nil, localError(apierr.Internal, "bad content_b64 from server for "+f.Path+": "+err.Error())
				}
			case f.DownloadURL != "":
				if data, err = c.Download(ctx, f.DownloadURL, f.Blob); err != nil {
					return nil, err
				}
			case f.Size == 0:
				data = []byte{}
			default:
				return nil, localError(apierr.Internal, "server sent no content for "+f.Path)
			}
			if got := client.BlobOf(data); got != f.Blob {
				return nil, localError(apierr.Internal, fmt.Sprintf("content of %s hashes to %s, server says %s", f.Path, got, f.Blob))
			}
			out[f.Path] = fetched{exists: true, blob: f.Blob, mode: f.Mode, data: data}
		}
	}
	return out, nil
}
