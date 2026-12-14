// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package recent_rolls

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/bigquery"
	"go.skia.org/infra/go/autoroll"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/now"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/util"
	"golang.org/x/oauth2"
	"google.golang.org/api/iterator"
	"google.golang.org/api/option"
)

const (
	// DefaultBigQueryDataset is the default BigQuery dataset name for autoroll.
	DefaultBigQueryDataset = "autoroll"
	// BigQueryRollsTable is the BigQuery table for roll history snapshots.
	BigQueryRollsTable = "rolls"

	defaultBQPutTimeout   = 30 * time.Second
	defaultBQQueryTimeout = 30 * time.Second

	// Per-field caps so externally-influenced strings/slices (commit subjects,
	// trybot lists) cannot exceed BigQuery streaming request limits.
	maxBQSubjectBytes  = 4 * 1024
	maxBQTryFieldBytes = 512
	maxBQPatchsets     = 128
	maxBQTryResults    = 128

	// Bounded FIFO cap for in-memory roll dedup state.
	maxCachedRollDigests = 256

	// Conservative bounds inside BigQuery's streaming partition window
	// ([now - 10 years, now + 1 year]) to avoid rejecting ancient or
	// mis-clocked rows.
	minBQPartitionAge    = 9 * 365 * 24 * time.Hour
	maxBQPartitionFuture = 300 * 24 * time.Hour
)

var (
	// BigQuery TIMESTAMP supports [0001-01-01 00:00:00 UTC, 9999-12-31 23:59:59.999999 UTC].
	minBQTimestamp = time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC)
	maxBQTimestamp = time.Date(9999, 12, 31, 23, 59, 59, 999999000, time.UTC)

	validBQProjectRe = regexp.MustCompile(`^[A-Za-z0-9._:-]+$`)
	validBQDatasetRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)
)

// TryResultRow matches the repeated RECORD schema for autoroll.rolls.try_results.
type TryResultRow struct {
	Builder  string                 `bigquery:"builder"`
	Category string                 `bigquery:"category"`
	Created  bigquery.NullTimestamp `bigquery:"created"`
	Result   string                 `bigquery:"result"`
	Status   string                 `bigquery:"status"`
	URL      string                 `bigquery:"url"`
}

// RollRow matches the BigQuery schema for autoroll.rolls.
type RollRow struct {
	RollerID        string                 `bigquery:"roller_id"`
	Issue           int64                  `bigquery:"issue"`
	Modified        time.Time              `bigquery:"modified"`
	ExportedAt      time.Time              `bigquery:"exported_at"`
	Created         bigquery.NullTimestamp `bigquery:"created"`
	RollingFrom     string                 `bigquery:"rolling_from"`
	RollingTo       string                 `bigquery:"rolling_to"`
	Subject         string                 `bigquery:"subject"`
	Result          string                 `bigquery:"result"`
	Closed          bool                   `bigquery:"closed"`
	Committed       bool                   `bigquery:"committed"`
	IsDryRun        bool                   `bigquery:"is_dry_run"`
	DryRunFinished  bool                   `bigquery:"dry_run_finished"`
	DryRunSuccess   bool                   `bigquery:"dry_run_success"`
	CqFinished      bool                   `bigquery:"cq_finished"`
	CqSuccess       bool                   `bigquery:"cq_success"`
	HumanIntervened bool                   `bigquery:"human_intervened"`
	Manual          bool                   `bigquery:"manual"`
	Attempt         int64                  `bigquery:"attempt"`
	AttemptStart    bigquery.NullTimestamp `bigquery:"attempt_start"`
	Patchsets       []int64                `bigquery:"patchsets"`
	TryResults      []TryResultRow         `bigquery:"try_results"`
}

// bqRollsStore abstracts BigQuery streaming writes and reads for testing.
type bqRollsStore interface {
	PutRoll(ctx context.Context, row *RollRow) error
	GetRoll(ctx context.Context, rollerID string, issue int64) (*RollRow, error)
	GetRolls(ctx context.Context, rollerID string, offset, limit int) ([]*RollRow, error)
	Close() error
}

type bigQueryRollsStore struct {
	client       *bigquery.Client
	project      string
	dataset      string
	putTimeout   time.Duration
	queryTimeout time.Duration
}

func newBigQueryRollsStore(ctx context.Context, project, dataset string, ts oauth2.TokenSource) (*bigQueryRollsStore, error) {
	if project == "" {
		return nil, skerr.Fmt("BigQuery project is required")
	}
	if !validBQProjectRe.MatchString(project) {
		return nil, skerr.Fmt("invalid BigQuery project %q", project)
	}
	if dataset == "" {
		dataset = DefaultBigQueryDataset
	}
	if !validBQDatasetRe.MatchString(dataset) {
		return nil, skerr.Fmt("invalid BigQuery dataset %q", dataset)
	}
	var opts []option.ClientOption
	if ts != nil {
		opts = append(opts, option.WithTokenSource(ts))
	}
	client, err := bigquery.NewClient(ctx, project, opts...)
	if err != nil {
		return nil, skerr.Wrapf(err, "failed to create BigQuery client for project %q", project)
	}
	return &bigQueryRollsStore{
		client:       client,
		project:      project,
		dataset:      dataset,
		putTimeout:   defaultBQPutTimeout,
		queryTimeout: defaultBQQueryTimeout,
	}, nil
}

func rollInsertID(r *RollRow) string {
	return fmt.Sprintf("%s:%d:%s", r.RollerID, r.Issue, rollRowDigest(r))
}

func (b *bigQueryRollsStore) PutRoll(ctx context.Context, row *RollRow) error {
	ins := b.client.Dataset(b.dataset).Table(BigQueryRollsTable).Inserter()
	ins.SkipInvalidRows = true
	saver := &bigquery.StructSaver{Struct: row, InsertID: rollInsertID(row)}
	putCtx, cancel := context.WithTimeout(ctx, b.putTimeout)
	defer cancel()
	if err := ins.Put(putCtx, []*bigquery.StructSaver{saver}); err != nil {
		var pme bigquery.PutMultiError
		if errors.As(err, &pme) {
			for _, rowErr := range pme {
				sklog.Errorf("BigQuery row insert error for roll row roller=%s issue=%d: %s", row.RollerID, row.Issue, rowErr.Error())
			}
		}
		return skerr.Wrap(err)
	}
	return nil
}

const selectRollColumns = `
	roller_id,
	issue,
	modified,
	exported_at,
	created,
	COALESCE(rolling_from, '') AS rolling_from,
	COALESCE(rolling_to, '') AS rolling_to,
	COALESCE(subject, '') AS subject,
	COALESCE(result, '') AS result,
	COALESCE(closed, FALSE) AS closed,
	COALESCE(committed, FALSE) AS committed,
	COALESCE(is_dry_run, FALSE) AS is_dry_run,
	COALESCE(dry_run_finished, FALSE) AS dry_run_finished,
	COALESCE(dry_run_success, FALSE) AS dry_run_success,
	COALESCE(cq_finished, FALSE) AS cq_finished,
	COALESCE(cq_success, FALSE) AS cq_success,
	COALESCE(human_intervened, FALSE) AS human_intervened,
	COALESCE(manual, FALSE) AS manual,
	COALESCE(attempt, 0) AS attempt,
	attempt_start,
	patchsets,
	ARRAY(
		SELECT AS STRUCT
			COALESCE(tr.builder, '') AS builder,
			COALESCE(tr.category, '') AS category,
			tr.created AS created,
			COALESCE(tr.result, '') AS result,
			COALESCE(tr.status, '') AS status,
			COALESCE(tr.url, '') AS url
		FROM UNNEST(try_results) AS tr WITH OFFSET AS pos
		ORDER BY pos
	) AS try_results
`

func (b *bigQueryRollsStore) GetRoll(ctx context.Context, rollerID string, issue int64) (*RollRow, error) {
	queryCtx, cancel := context.WithTimeout(ctx, b.queryTimeout)
	defer cancel()

	q := b.client.Query(fmt.Sprintf(`
		SELECT %s
		FROM `+"`%s.%s.%s`"+`
		WHERE roller_id = @roller_id AND issue = @issue
		ORDER BY modified DESC, exported_at DESC
		LIMIT 1
	`, selectRollColumns, b.project, b.dataset, BigQueryRollsTable))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "roller_id", Value: rollerID},
		{Name: "issue", Value: issue},
	}
	it, err := q.Read(queryCtx)
	if err != nil {
		return nil, skerr.Wrapf(err, "querying roll %d for %s", issue, rollerID)
	}
	var row RollRow
	if err := it.Next(&row); err == iterator.Done {
		return nil, nil
	} else if err != nil {
		return nil, skerr.Wrapf(err, "reading roll %d for %s", issue, rollerID)
	}
	return &row, nil
}

func (b *bigQueryRollsStore) GetRolls(ctx context.Context, rollerID string, offset, limit int) ([]*RollRow, error) {
	if limit <= 0 {
		limit = loadRollsPageSize
	}
	if offset < 0 {
		offset = 0
	}
	queryCtx, cancel := context.WithTimeout(ctx, b.queryTimeout)
	defer cancel()

	q := b.client.Query(fmt.Sprintf(`
		SELECT %s
		FROM `+"`%s.%s.%s`"+`
		WHERE roller_id = @roller_id
		QUALIFY ROW_NUMBER() OVER (PARTITION BY issue ORDER BY modified DESC, exported_at DESC) = 1
		ORDER BY COALESCE(created, modified) DESC, issue DESC
		LIMIT @limit OFFSET @offset
	`, selectRollColumns, b.project, b.dataset, BigQueryRollsTable))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "roller_id", Value: rollerID},
		{Name: "limit", Value: int64(limit)},
		{Name: "offset", Value: int64(offset)},
	}
	it, err := q.Read(queryCtx)
	if err != nil {
		return nil, skerr.Wrapf(err, "querying rolls for %s", rollerID)
	}
	var rows []*RollRow
	for {
		var row RollRow
		err := it.Next(&row)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, skerr.Wrapf(err, "reading rolls for %s", rollerID)
		}
		r := row
		rows = append(rows, &r)
	}
	return rows, nil
}

func (b *bigQueryRollsStore) Close() error {
	return skerr.Wrap(b.client.Close())
}

type rollKey struct {
	rollerID string
	issue    int64
}

// BigQueryDB implements DB using the BigQuery autoroll.rolls table.
//
// BigQueryDB is intended as a secondary analytics sink (for example wrapped
// with NewBestEffortDB inside MultiDB) rather than a primary operational DB:
// AutoRollIssue.Comments are not stored in BigQuery, and calling Get/GetRolls
// requires bigquery.jobs.create permission on the target GCP project.
type BigQueryDB struct {
	store      bqRollsStore
	maxEntries int

	mtx            sync.Mutex
	lastRollDigest map[rollKey]string
	digestOrder    []rollKey
	skippedRollTS  map[rollKey]time.Time
	skippedOrder   []rollKey

	rollsWritten metrics2.Counter
	writeErrors  metrics2.Counter
	skippedRows  metrics2.Counter
}

// NewBigQueryDB returns a BigQueryDB instance for the given GCP project and
// dataset. If dataset is empty, DefaultBigQueryDataset is used.
func NewBigQueryDB(ctx context.Context, project, dataset string, ts oauth2.TokenSource) (*BigQueryDB, error) {
	store, err := newBigQueryRollsStore(ctx, project, dataset, ts)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	return newBigQueryDB(store), nil
}

func newBigQueryDB(store bqRollsStore) *BigQueryDB {
	return &BigQueryDB{
		store:          store,
		maxEntries:     maxCachedRollDigests,
		lastRollDigest: map[rollKey]string{},
		skippedRollTS:  map[rollKey]time.Time{},
		rollsWritten:   metrics2.GetCounter("autoroll_bq_written_rows", map[string]string{"table": BigQueryRollsTable}),
		writeErrors:    metrics2.GetCounter("autoroll_bq_write_errors", map[string]string{"table": BigQueryRollsTable}),
		skippedRows:    metrics2.GetCounter("autoroll_bq_skipped_rows", map[string]string{"table": BigQueryRollsTable}),
	}
}

// Close releases underlying BigQuery client resources.
func (d *BigQueryDB) Close() error {
	if d.store == nil {
		return nil
	}
	return skerr.Wrap(d.store.Close())
}

func (d *BigQueryDB) recordDigestLocked(key rollKey, digest string) {
	if _, exists := d.lastRollDigest[key]; !exists {
		d.digestOrder = append(d.digestOrder, key)
	}
	d.lastRollDigest[key] = digest
	maxCap := d.maxEntries
	if maxCap <= 0 {
		maxCap = maxCachedRollDigests
	}
	for len(d.digestOrder) > maxCap {
		evict := d.digestOrder[0]
		d.digestOrder[0] = rollKey{}
		d.digestOrder = d.digestOrder[1:]
		delete(d.lastRollDigest, evict)
	}
}

func (d *BigQueryDB) recordSkippedRollLocked(key rollKey, ts time.Time) {
	if _, exists := d.skippedRollTS[key]; !exists {
		d.skippedOrder = append(d.skippedOrder, key)
	}
	d.skippedRollTS[key] = ts
	maxCap := d.maxEntries
	if maxCap <= 0 {
		maxCap = maxCachedRollDigests
	}
	for len(d.skippedOrder) > maxCap {
		evict := d.skippedOrder[0]
		d.skippedOrder[0] = rollKey{}
		d.skippedOrder = d.skippedOrder[1:]
		delete(d.skippedRollTS, evict)
	}
}

// Put implements DB by streaming deduplicated roll snapshots to BigQuery.
func (d *BigQueryDB) Put(ctx context.Context, roller string, roll *autoroll.AutoRollIssue) error {
	if roller == "" {
		return skerr.Fmt("roller is required")
	}
	if roll == nil {
		return skerr.Fmt("roll is required for %s", roller)
	}
	if roll.Issue == 0 {
		return skerr.Fmt("roll issue is required for %s", roller)
	}

	d.mtx.Lock()
	defer d.mtx.Unlock()

	if err := ctx.Err(); err != nil {
		return skerr.Wrap(err)
	}

	exportedAt := now.Now(ctx).UTC()
	mod := rollModifiedTime(roll)
	if util.TimeIsZero(mod) {
		mod = exportedAt
	}
	key := rollKey{rollerID: roller, issue: roll.Issue}
	if !withinBQPartitionBounds(mod, exportedAt) {
		if prev, ok := d.skippedRollTS[key]; !ok || !prev.Equal(mod) {
			sklog.Warningf("Skipping out-of-window roll modified timestamp %s for roller %s issue %d", mod, roller, roll.Issue)
			d.skippedRows.Inc(1)
			d.recordSkippedRollLocked(key, mod)
		}
		return nil
	}
	delete(d.skippedRollTS, key)

	row := buildRollRow(roller, roll, mod, exportedAt)
	digest := rollRowDigest(row)
	if prev, ok := d.lastRollDigest[key]; ok && prev == digest {
		return nil
	}

	err := d.store.PutRoll(ctx, row)
	if err == nil {
		d.recordDigestLocked(key, digest)
		d.rollsWritten.Inc(1)
		return nil
	}

	var pme bigquery.PutMultiError
	if errors.As(err, &pme) && len(pme) == 1 && isPermanentBQRowError(pme[0]) {
		// Mark permanently invalid rows committed so a single malformed roll
		// is logged and counted once rather than retrying forever.
		d.recordDigestLocked(key, digest)
		d.writeErrors.Inc(1)
		return nil
	}
	d.writeErrors.Inc(1)
	return skerr.Wrapf(err, "BigQuery roll write failed for %s issue %d", roller, roll.Issue)
}

// Get implements DB.
func (d *BigQueryDB) Get(ctx context.Context, roller string, issue int64) (*autoroll.AutoRollIssue, error) {
	if roller == "" {
		return nil, skerr.Fmt("roller is required")
	}
	row, err := d.store.GetRoll(ctx, roller, issue)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	if row == nil {
		return nil, fmt.Errorf("Could not find issue %d", issue)
	}
	return rollFromBQRow(row), nil
}

// GetRolls implements DB.
func (d *BigQueryDB) GetRolls(ctx context.Context, roller string, cursor string) ([]*autoroll.AutoRollIssue, string, error) {
	if roller == "" {
		return nil, "", skerr.Fmt("roller is required")
	}
	offset := 0
	if cursor != "" {
		parsed, err := strconv.Atoi(cursor)
		if err != nil || parsed < 0 {
			return nil, "", skerr.Fmt("invalid cursor %q", cursor)
		}
		offset = parsed
	}
	rows, err := d.store.GetRolls(ctx, roller, offset, loadRollsPageSize)
	if err != nil {
		return nil, "", skerr.Wrap(err)
	}
	rv := make([]*autoroll.AutoRollIssue, 0, len(rows))
	for _, r := range rows {
		rv = append(rv, rollFromBQRow(r))
	}
	nextCursor := ""
	if len(rv) == loadRollsPageSize {
		nextCursor = strconv.Itoa(offset + len(rv))
	}
	return rv, nextCursor, nil
}

var _ DB = &BigQueryDB{}

// bestEffortDB wraps a secondary DB so Put errors are logged rather than
// failing the caller (for example when paired with Datastore in MultiDB).
type bestEffortDB struct {
	DB
}

// NewBestEffortDB returns a DB wrapper that logs and suppresses Put errors.
func NewBestEffortDB(db DB) DB {
	return &bestEffortDB{DB: db}
}

// Put implements DB.
func (b *bestEffortDB) Put(ctx context.Context, roller string, roll *autoroll.AutoRollIssue) error {
	if err := b.DB.Put(ctx, roller, roll); err != nil {
		var issue int64
		if roll != nil {
			issue = roll.Issue
		}
		sklog.Errorf("Best-effort rolls DB write failed for %s issue %d: %s", roller, issue, err)
	}
	return nil
}

var _ DB = &bestEffortDB{}

func isPermanentBQRowError(rowErr bigquery.RowInsertionError) bool {
	if len(rowErr.Errors) == 0 {
		return false
	}
	for _, err := range rowErr.Errors {
		var bqErr *bigquery.Error
		if !errors.As(err, &bqErr) || bqErr.Reason != "invalid" {
			return false
		}
	}
	return true
}

func writeHashString(h interface{ Write([]byte) (int, error) }, s string) {
	var lenBuf [8]byte
	binary.LittleEndian.PutUint64(lenBuf[:], uint64(len(s)))
	_, _ = h.Write(lenBuf[:])
	_, _ = h.Write([]byte(s))
}

func writeHashInt64(h interface{ Write([]byte) (int, error) }, v int64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(v))
	_, _ = h.Write(buf[:])
}

func writeHashBool(h interface{ Write([]byte) (int, error) }, v bool) {
	if v {
		_, _ = h.Write([]byte{1})
	} else {
		_, _ = h.Write([]byte{0})
	}
}

func writeHashNullTS(h interface{ Write([]byte) (int, error) }, ts bigquery.NullTimestamp) {
	writeHashBool(h, ts.Valid)
	if ts.Valid {
		writeHashInt64(h, ts.Timestamp.UTC().UnixMicro())
	}
}

func rollRowDigest(r *RollRow) string {
	h := sha256.New()
	writeHashString(h, r.RollerID)
	writeHashInt64(h, r.Issue)
	writeHashInt64(h, r.Modified.UTC().UnixMicro())
	writeHashNullTS(h, r.Created)
	writeHashString(h, r.RollingFrom)
	writeHashString(h, r.RollingTo)
	writeHashString(h, r.Subject)
	writeHashString(h, r.Result)
	writeHashBool(h, r.Closed)
	writeHashBool(h, r.Committed)
	writeHashBool(h, r.IsDryRun)
	writeHashBool(h, r.DryRunFinished)
	writeHashBool(h, r.DryRunSuccess)
	writeHashBool(h, r.CqFinished)
	writeHashBool(h, r.CqSuccess)
	writeHashBool(h, r.HumanIntervened)
	writeHashBool(h, r.Manual)
	writeHashInt64(h, r.Attempt)
	writeHashNullTS(h, r.AttemptStart)
	writeHashInt64(h, int64(len(r.Patchsets)))
	for _, ps := range r.Patchsets {
		writeHashInt64(h, ps)
	}
	writeHashInt64(h, int64(len(r.TryResults)))
	for _, tr := range r.TryResults {
		writeHashString(h, tr.Builder)
		writeHashString(h, tr.Category)
		writeHashNullTS(h, tr.Created)
		writeHashString(h, tr.Result)
		writeHashString(h, tr.Status)
		writeHashString(h, tr.URL)
	}
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	cut := maxBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func withinBQPartitionBounds(ts, ref time.Time) bool {
	return !ts.Before(ref.Add(-minBQPartitionAge)) && !ts.After(ref.Add(maxBQPartitionFuture))
}

func rollModifiedTime(r *autoroll.AutoRollIssue) time.Time {
	if !util.TimeIsZero(r.Modified) {
		return r.Modified.UTC()
	}
	if !util.TimeIsZero(r.Created) {
		return r.Created.UTC()
	}
	return time.Time{}
}

func buildRollRow(rollerID string, r *autoroll.AutoRollIssue, modified, exportedAt time.Time) *RollRow {
	patchsetLen := len(r.Patchsets)
	if patchsetLen > maxBQPatchsets {
		patchsetLen = maxBQPatchsets
	}
	patchsets := make([]int64, patchsetLen)
	copy(patchsets, r.Patchsets[:patchsetLen])

	tryCap := len(r.TryResults)
	if tryCap > maxBQTryResults {
		tryCap = maxBQTryResults
	}
	tryResults := make([]TryResultRow, 0, tryCap)
	for _, tr := range r.TryResults {
		if tr == nil {
			continue
		}
		if len(tryResults) >= maxBQTryResults {
			break
		}
		tryResults = append(tryResults, TryResultRow{
			Builder:  truncateUTF8(tr.Builder, maxBQTryFieldBytes),
			Category: truncateUTF8(tr.Category, maxBQTryFieldBytes),
			Created:  nullBQTimestamp(tr.Created),
			Result:   truncateUTF8(tr.Result, maxBQTryFieldBytes),
			Status:   truncateUTF8(tr.Status, maxBQTryFieldBytes),
			URL:      truncateUTF8(tr.Url, maxBQTryFieldBytes),
		})
	}

	return &RollRow{
		RollerID:        rollerID,
		Issue:           r.Issue,
		Modified:        modified,
		ExportedAt:      exportedAt,
		Created:         nullBQTimestamp(r.Created),
		RollingFrom:     r.RollingFrom,
		RollingTo:       r.RollingTo,
		Subject:         truncateUTF8(r.Subject, maxBQSubjectBytes),
		Result:          r.Result,
		Closed:          r.Closed,
		Committed:       r.Committed,
		IsDryRun:        r.IsDryRun,
		DryRunFinished:  r.DryRunFinished,
		DryRunSuccess:   r.DryRunSuccess,
		CqFinished:      r.CqFinished,
		CqSuccess:       r.CqSuccess,
		HumanIntervened: r.HumanIntervened,
		Manual:          r.Manual,
		Attempt:         int64(r.Attempt),
		AttemptStart:    nullBQTimestamp(r.AttemptStart),
		Patchsets:       patchsets,
		TryResults:      tryResults,
	}
}

func rollFromBQRow(rr *RollRow) *autoroll.AutoRollIssue {
	r := &autoroll.AutoRollIssue{
		Issue:           rr.Issue,
		Modified:        rr.Modified.UTC(),
		RollingFrom:     rr.RollingFrom,
		RollingTo:       rr.RollingTo,
		Subject:         rr.Subject,
		Result:          rr.Result,
		Closed:          rr.Closed,
		Committed:       rr.Committed,
		IsDryRun:        rr.IsDryRun,
		DryRunFinished:  rr.DryRunFinished,
		DryRunSuccess:   rr.DryRunSuccess,
		CqFinished:      rr.CqFinished,
		CqSuccess:       rr.CqSuccess,
		HumanIntervened: rr.HumanIntervened,
		Manual:          rr.Manual,
		Attempt:         int(rr.Attempt),
	}
	if rr.Created.Valid {
		r.Created = rr.Created.Timestamp.UTC()
	}
	if rr.AttemptStart.Valid {
		r.AttemptStart = rr.AttemptStart.Timestamp.UTC()
	}
	if len(rr.Patchsets) > 0 {
		r.Patchsets = make([]int64, len(rr.Patchsets))
		copy(r.Patchsets, rr.Patchsets)
	}
	if len(rr.TryResults) > 0 {
		r.TryResults = make([]*autoroll.TryResult, 0, len(rr.TryResults))
		for _, tr := range rr.TryResults {
			res := &autoroll.TryResult{
				Builder:  tr.Builder,
				Category: tr.Category,
				Result:   tr.Result,
				Status:   tr.Status,
				Url:      tr.URL,
			}
			if tr.Created.Valid {
				res.Created = tr.Created.Timestamp.UTC()
			}
			r.TryResults = append(r.TryResults, res)
		}
	}
	return r
}

func nullBQTimestamp(t time.Time) bigquery.NullTimestamp {
	if util.TimeIsZero(t) {
		return bigquery.NullTimestamp{}
	}
	u := t.UTC()
	if u.Before(minBQTimestamp) || u.After(maxBQTimestamp) {
		return bigquery.NullTimestamp{}
	}
	return bigquery.NullTimestamp{Timestamp: u, Valid: true}
}
