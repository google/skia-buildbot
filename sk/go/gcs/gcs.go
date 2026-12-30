// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package gcs

import (
	"context"
	"errors"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"cloud.google.com/go/storage"
	"github.com/urfave/cli/v2"
	"go.chromium.org/luci/lucictx"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/option"

	"go.skia.org/infra/go/auth"
	skgcs "go.skia.org/infra/go/gcs"
	"go.skia.org/infra/go/luciauth"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/util"
)

const (
	flagGzip       = "gzip"
	defaultWorkers = 16
	uploadTimeout  = 5 * time.Minute
	attemptTimeout = 1 * time.Minute
	minChunkSize   = 256 * 1024
	maxChunkSize   = 16 * 1024 * 1024
)

type uploadTarget struct {
	localPath string
	gcsPath   string
}

// Command returns a cli.Command instance which represents the "gcs" command.
func Command() *cli.Command {
	return &cli.Command{
		Name:        "gcs",
		Description: "Interact with Google Cloud Storage.",
		Usage:       "gcs <subcommand>",
		Subcommands: []*cli.Command{
			{
				Name:        "upload",
				Usage:       "Upload a local file or glob pattern to Google Cloud Storage.",
				ArgsUsage:   "<src> <gs://bucket[/path]>",
				Description: "Upload a local file or glob pattern to Google Cloud Storage.",
				Flags: []cli.Flag{
					&cli.BoolFlag{
						Name:    flagGzip,
						Aliases: []string{"z"},
						Usage:   "Gzip-compress uploaded files and set Content-Encoding: gzip.",
					},
				},
				Action: func(c *cli.Context) error {
					args := c.Args().Slice()
					if len(args) != 2 {
						return skerr.Fmt("expected <src> and <gs://bucket[/path]>")
					}
					return cmdUpload(c.Context, args[0], args[1], c.Bool(flagGzip))
				},
			},
		},
	}
}

func cmdUpload(ctx context.Context, src, dst string, gzipCompress bool) error {
	bucket, dstPrefix, dstIsDir, err := parseGCSURL(dst)
	if err != nil {
		return skerr.Wrap(err)
	}
	targets, err := resolveTargets(src, dstPrefix, dstIsDir)
	if err != nil {
		return skerr.Wrap(err)
	}
	client, err := newStorageClient(ctx)
	if err != nil {
		return skerr.Wrap(err)
	}
	defer util.Close(client)

	return skerr.Wrap(uploadFiles(ctx, client, bucket, targets, gzipCompress))
}

func useLUCIAuth(ctx context.Context) bool {
	if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") != "" {
		return false
	}
	localAuth := lucictx.GetLocalAuth(ctx)
	return localAuth != nil && localAuth.DefaultAccountId != ""
}

func newHTTPClient(ts oauth2.TokenSource) *http.Client {
	base := http.DefaultTransport
	if t, ok := base.(*http.Transport); ok {
		tc := t.Clone()
		if tc.MaxIdleConnsPerHost < defaultWorkers {
			tc.MaxIdleConnsPerHost = defaultWorkers
		}
		base = tc
	}
	return &http.Client{
		Transport: &oauth2.Transport{
			Base:   base,
			Source: ts,
		},
		Timeout: attemptTimeout,
	}
}

func newStorageClient(ctx context.Context) (*storage.Client, error) {
	var ts oauth2.TokenSource
	var err error
	if useLUCIAuth(ctx) {
		ts, err = luciauth.NewLUCIContextTokenSource(auth.ScopeReadWrite)
	} else {
		ts, err = google.DefaultTokenSource(ctx, auth.ScopeReadWrite)
	}
	if err != nil {
		return nil, skerr.Wrapf(err, "creating OAuth token source")
	}
	storageClient, err := storage.NewClient(ctx, option.WithHTTPClient(newHTTPClient(ts)), option.WithoutAuthentication())
	if err != nil {
		return nil, skerr.Wrapf(err, "creating GCS client")
	}
	storageClient.SetRetry(storage.WithPolicy(storage.RetryAlways))
	return storageClient, nil
}

func parseGCSURL(raw string) (bucket, objPrefix string, isDir bool, err error) {
	rest, ok := strings.CutPrefix(raw, "gs://")
	if !ok {
		return "", "", false, skerr.Fmt("destination %q must start with gs://", raw)
	}
	hasTrailingSlash := strings.HasSuffix(rest, "/")
	bucket, rawPath := skgcs.SplitGSPath(rest)
	if bucket == "" {
		return "", "", false, skerr.Fmt("invalid GCS destination %q", raw)
	}
	objPrefix = strings.Trim(rawPath, "/")
	return bucket, objPrefix, objPrefix == "" || hasTrailingSlash, nil
}

func resolveTargets(src, dstPrefix string, dstIsDir bool) ([]uploadTarget, error) {
	if fi, err := os.Stat(src); err == nil {
		if fi.IsDir() {
			return nil, skerr.Fmt("%q is a directory", src)
		}
		gcsPath := dstPrefix
		if dstIsDir {
			gcsPath = path.Join(dstPrefix, filepath.Base(src))
		}
		return []uploadTarget{{localPath: src, gcsPath: gcsPath}}, nil
	} else if errors.Is(err, os.ErrPermission) {
		return nil, skerr.Wrap(err)
	}

	matches, err := filepath.Glob(src)
	if err != nil {
		return nil, skerr.Wrapf(err, "expanding %q", src)
	}
	if len(matches) == 0 {
		return nil, skerr.Fmt("no files matched %q", src)
	}
	treatDstAsDir := dstIsDir || strings.ContainsAny(src, "*?[") || len(matches) > 1
	targets := make([]uploadTarget, 0, len(matches))
	seen := make(map[string]struct{}, len(matches))
	for _, localPath := range matches {
		fi, err := os.Stat(localPath)
		if err != nil {
			return nil, skerr.Wrap(err)
		}
		if fi.IsDir() {
			return nil, skerr.Fmt("%q is a directory", localPath)
		}
		gcsPath := dstPrefix
		if treatDstAsDir {
			gcsPath = path.Join(dstPrefix, filepath.Base(localPath))
		}
		if _, dup := seen[gcsPath]; dup {
			return nil, skerr.Fmt("multiple files map to destination %q", gcsPath)
		}
		seen[gcsPath] = struct{}{}
		targets = append(targets, uploadTarget{localPath: localPath, gcsPath: gcsPath})
	}
	return targets, nil
}

func chunkSizeForFile(fileSize int64) int {
	if fileSize <= 0 {
		return minChunkSize
	}
	if fileSize >= maxChunkSize {
		return maxChunkSize
	}
	// Media strictly smaller than ChunkSize uploads in a single multipart request.
	return min(int((fileSize/minChunkSize+1)*minChunkSize), maxChunkSize)
}

func uploadFiles(ctx context.Context, client *storage.Client, bucket string, targets []uploadTarget, gzipCompress bool) error {
	eg, gctx := errgroup.WithContext(ctx)
	eg.SetLimit(defaultWorkers)
	for _, t := range targets {
		if gctx.Err() != nil {
			break
		}
		eg.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			if err := uploadOneFile(gctx, client, bucket, t, gzipCompress); err != nil {
				return skerr.Wrapf(err, "uploading %s to gs://%s/%s", t.localPath, bucket, t.gcsPath)
			}
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return skerr.Wrap(err)
	}
	return skerr.Wrap(ctx.Err())
}

func uploadOneFile(ctx context.Context, client *storage.Client, bucket string, target uploadTarget, gzipCompress bool) error {
	ctx, cancel := context.WithTimeout(ctx, uploadTimeout)
	defer cancel()

	f, err := os.Open(target.localPath)
	if err != nil {
		return skerr.Wrap(err)
	}
	defer util.Close(f)

	fi, err := f.Stat()
	if err != nil {
		return skerr.Wrap(err)
	}

	w := client.Bucket(bucket).Object(target.gcsPath).NewWriter(ctx)
	w.ChunkSize = chunkSizeForFile(fi.Size())
	w.ChunkRetryDeadline = uploadTimeout

	contentType := mime.TypeByExtension(strings.ToLower(filepath.Ext(target.localPath)))
	if gzipCompress {
		w.ContentEncoding = "gzip"
		if contentType == "" {
			contentType = "application/octet-stream"
		}
	}
	w.ContentType = contentType

	if gzipCompress {
		err = util.WithGzipWriter(w, func(gw io.Writer) error {
			_, err := io.Copy(gw, f)
			return err
		})
	} else {
		_, err = io.Copy(w, f)
	}
	if err != nil {
		return skerr.Wrap(err)
	}
	return skerr.Wrap(w.Close())
}
