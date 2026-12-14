// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package status

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	"cloud.google.com/go/bigquery"
	"go.skia.org/infra/autoroll/go/modes"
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
	// BigQueryStatusTable is the BigQuery table for roller status snapshots.
	BigQueryStatusTable = "status"

	defaultBQPutTimeout   = 30 * time.Second
	defaultBQQueryTimeout = 30 * time.Second

	// Per-field cap so externally-influenced error logs cannot exceed BigQuery
	// streaming request limits.
	maxBQErrorBytes = 64 * 1024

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

// StatusRow matches the BigQuery schema for autoroll.status.
type StatusRow struct {
	RollerID                    string                 `bigquery:"roller_id"`
	Timestamp                   time.Time              `bigquery:"timestamp"`
	ExportedAt                  time.Time              `bigquery:"exported_at"`
	Status                      string                 `bigquery:"status"`
	Mode                        string                 `bigquery:"mode"`
	ParentName                  string                 `bigquery:"parent_name"`
	ChildName                   string                 `bigquery:"child_name"`
	CurrentRollRev              string                 `bigquery:"current_roll_rev"`
	LastRollRev                 string                 `bigquery:"last_roll_rev"`
	NumFailedRolls              int64                  `bigquery:"num_failed_rolls"`
	NumNotRolledCommits         int64                  `bigquery:"num_not_rolled_commits"`
	LastSuccessfulRollTimestamp bigquery.NullTimestamp `bigquery:"last_successful_roll_timestamp"`
	ThrottledUntil              bigquery.NullTimestamp `bigquery:"throttled_until"`
	CurrentRollIssue            bigquery.NullInt64     `bigquery:"current_roll_issue"`
	CurrentRollResult           bigquery.NullString    `bigquery:"current_roll_result"`
	LastRollIssue               bigquery.NullInt64     `bigquery:"last_roll_issue"`
	LastRollResult              bigquery.NullString    `bigquery:"last_roll_result"`
	Error                       bigquery.NullString    `bigquery:"error"`
}

// bqStatusStore abstracts BigQuery streaming writes and reads for testing.
type bqStatusStore interface {
	PutStatus(ctx context.Context, row *StatusRow) error
	GetLatestStatus(ctx context.Context, rollerID string) (*StatusRow, error)
	Close() error
}

type bigQueryStatusStore struct {
	client       *bigquery.Client
	project      string
	dataset      string
	putTimeout   time.Duration
	queryTimeout time.Duration
}

func newBigQueryStatusStore(ctx context.Context, project, dataset string, ts oauth2.TokenSource) (*bigQueryStatusStore, error) {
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
	return &bigQueryStatusStore{
		client:       client,
		project:      project,
		dataset:      dataset,
		putTimeout:   defaultBQPutTimeout,
		queryTimeout: defaultBQQueryTimeout,
	}, nil
}

func statusInsertID(r *StatusRow) string {
	return fmt.Sprintf("%s:%s", r.RollerID, statusRowDigest(r))
}

func (b *bigQueryStatusStore) PutStatus(ctx context.Context, row *StatusRow) error {
	ins := b.client.Dataset(b.dataset).Table(BigQueryStatusTable).Inserter()
	ins.SkipInvalidRows = true
	saver := &bigquery.StructSaver{Struct: row, InsertID: statusInsertID(row)}
	putCtx, cancel := context.WithTimeout(ctx, b.putTimeout)
	defer cancel()
	if err := ins.Put(putCtx, []*bigquery.StructSaver{saver}); err != nil {
		var pme bigquery.PutMultiError
		if errors.As(err, &pme) {
			for _, rowErr := range pme {
				sklog.Errorf("BigQuery row insert error for status row roller=%s: %s", row.RollerID, rowErr.Error())
			}
		}
		return skerr.Wrap(err)
	}
	return nil
}

func (b *bigQueryStatusStore) GetLatestStatus(ctx context.Context, rollerID string) (*StatusRow, error) {
	queryCtx, cancel := context.WithTimeout(ctx, b.queryTimeout)
	defer cancel()

	// COALESCE nullable scalar columns so rows written externally with NULLs
	// still scan cleanly into Go value fields.
	q := b.client.Query(fmt.Sprintf(`
		SELECT
			roller_id,
			timestamp,
			exported_at,
			COALESCE(status, '') AS status,
			COALESCE(mode, '') AS mode,
			COALESCE(parent_name, '') AS parent_name,
			COALESCE(child_name, '') AS child_name,
			COALESCE(current_roll_rev, '') AS current_roll_rev,
			COALESCE(last_roll_rev, '') AS last_roll_rev,
			COALESCE(num_failed_rolls, 0) AS num_failed_rolls,
			COALESCE(num_not_rolled_commits, 0) AS num_not_rolled_commits,
			last_successful_roll_timestamp,
			throttled_until,
			current_roll_issue,
			current_roll_result,
			last_roll_issue,
			last_roll_result,
			error
		FROM `+"`%s.%s.%s`"+`
		WHERE roller_id = @roller_id
		ORDER BY timestamp DESC, exported_at DESC
		LIMIT 1
	`, b.project, b.dataset, BigQueryStatusTable))
	q.Parameters = []bigquery.QueryParameter{
		{Name: "roller_id", Value: rollerID},
	}
	it, err := q.Read(queryCtx)
	if err != nil {
		return nil, skerr.Wrapf(err, "querying latest status for %s", rollerID)
	}
	var row StatusRow
	if err := it.Next(&row); err == iterator.Done {
		return nil, nil
	} else if err != nil {
		return nil, skerr.Wrapf(err, "reading latest status for %s", rollerID)
	}
	return &row, nil
}

func (b *bigQueryStatusStore) Close() error {
	return skerr.Wrap(b.client.Close())
}

// BigQueryDB implements DB using the BigQuery autoroll.status table.
//
// BigQueryDB is intended as a secondary analytics sink (for example wrapped
// with NewBestEffortDB inside MultiDB) rather than a primary operational DB:
// UI-only config fields and roll history (stored separately in
// recent_rolls.BigQueryDB) are not populated here, and calling Get requires
// bigquery.jobs.create permission on the target GCP project.
type BigQueryDB struct {
	store bqStatusStore

	mtx              sync.Mutex
	lastStatusDigest map[string]string
	skippedStatusTS  map[string]time.Time

	statusWritten metrics2.Counter
	writeErrors   metrics2.Counter
	skippedRows   metrics2.Counter
}

// NewBigQueryDB returns a BigQueryDB instance for the given GCP project and
// dataset. If dataset is empty, DefaultBigQueryDataset is used.
func NewBigQueryDB(ctx context.Context, project, dataset string, ts oauth2.TokenSource) (*BigQueryDB, error) {
	store, err := newBigQueryStatusStore(ctx, project, dataset, ts)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	return newBigQueryDB(store), nil
}

func newBigQueryDB(store bqStatusStore) *BigQueryDB {
	return &BigQueryDB{
		store:            store,
		lastStatusDigest: map[string]string{},
		skippedStatusTS:  map[string]time.Time{},
		statusWritten:    metrics2.GetCounter("autoroll_bq_written_rows", map[string]string{"table": BigQueryStatusTable}),
		writeErrors:      metrics2.GetCounter("autoroll_bq_write_errors", map[string]string{"table": BigQueryStatusTable}),
		skippedRows:      metrics2.GetCounter("autoroll_bq_skipped_rows", map[string]string{"table": BigQueryStatusTable}),
	}
}

// Close implements DB.
func (d *BigQueryDB) Close() error {
	if d.store == nil {
		return nil
	}
	return skerr.Wrap(d.store.Close())
}

// Get implements DB. Returns nil, nil if no status exists for rollerName.
func (d *BigQueryDB) Get(ctx context.Context, rollerName string) (*AutoRollStatus, error) {
	if rollerName == "" {
		return nil, skerr.Fmt("rollerName is required")
	}
	statusRow, err := d.store.GetLatestStatus(ctx, rollerName)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	if statusRow == nil {
		return nil, nil
	}
	return statusFromBQRow(statusRow), nil
}

// Set implements DB by streaming deduplicated status snapshots for rollerName
// to BigQuery.
func (d *BigQueryDB) Set(ctx context.Context, rollerName string, st *AutoRollStatus) error {
	if rollerName == "" {
		return skerr.Fmt("rollerName is required")
	}
	if st == nil {
		return skerr.Fmt("AutoRollStatus is required for %s", rollerName)
	}

	d.mtx.Lock()
	defer d.mtx.Unlock()

	if err := ctx.Err(); err != nil {
		return skerr.Wrap(err)
	}

	exportedAt := now.Now(ctx).UTC()
	ts := st.Timestamp.UTC()
	if util.TimeIsZero(st.Timestamp) {
		ts = exportedAt
	}
	if !withinBQPartitionBounds(ts, exportedAt) {
		if prev, ok := d.skippedStatusTS[rollerName]; !ok || !prev.Equal(ts) {
			sklog.Warningf("Skipping out-of-window status timestamp %s for roller %s", ts, rollerName)
			d.skippedRows.Inc(1)
			d.skippedStatusTS[rollerName] = ts
		}
		return nil
	}
	delete(d.skippedStatusTS, rollerName)

	row := buildStatusRow(rollerName, st, ts, exportedAt)
	digest := statusRowDigest(row)
	if prev, ok := d.lastStatusDigest[rollerName]; ok && prev == digest {
		return nil
	}

	err := d.store.PutStatus(ctx, row)
	if err == nil {
		d.lastStatusDigest[rollerName] = digest
		d.statusWritten.Inc(1)
		return nil
	}

	var pme bigquery.PutMultiError
	if errors.As(err, &pme) && len(pme) == 1 && isPermanentBQRowError(pme[0]) {
		// Mark permanently invalid rows committed so a single malformed
		// snapshot is logged and counted once rather than retrying forever.
		d.lastStatusDigest[rollerName] = digest
		d.writeErrors.Inc(1)
		return nil
	}
	d.writeErrors.Inc(1)
	return skerr.Wrapf(err, "BigQuery status write failed")
}

var _ DB = &BigQueryDB{}

// bestEffortDB wraps a secondary DB so Set errors are logged rather than
// failing the caller (for example when paired with Firestore in MultiDB).
type bestEffortDB struct {
	DB
}

// NewBestEffortDB returns a DB wrapper that logs and suppresses Set errors.
func NewBestEffortDB(db DB) DB {
	return &bestEffortDB{DB: db}
}

// Set implements DB.
func (b *bestEffortDB) Set(ctx context.Context, rollerName string, st *AutoRollStatus) error {
	if err := b.DB.Set(ctx, rollerName, st); err != nil {
		sklog.Errorf("Best-effort status DB write failed for %s: %s", rollerName, err)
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

func writeHashNullInt64(h interface{ Write([]byte) (int, error) }, v bigquery.NullInt64) {
	writeHashBool(h, v.Valid)
	if v.Valid {
		writeHashInt64(h, v.Int64)
	}
}

func writeHashNullString(h interface{ Write([]byte) (int, error) }, v bigquery.NullString) {
	writeHashBool(h, v.Valid)
	if v.Valid {
		writeHashString(h, v.StringVal)
	}
}

func statusRowDigest(r *StatusRow) string {
	h := sha256.New()
	writeHashString(h, r.RollerID)
	writeHashInt64(h, r.Timestamp.UTC().UnixMicro())
	writeHashString(h, r.Status)
	writeHashString(h, r.Mode)
	writeHashString(h, r.ParentName)
	writeHashString(h, r.ChildName)
	writeHashString(h, r.CurrentRollRev)
	writeHashString(h, r.LastRollRev)
	writeHashInt64(h, r.NumFailedRolls)
	writeHashInt64(h, r.NumNotRolledCommits)
	writeHashNullTS(h, r.LastSuccessfulRollTimestamp)
	writeHashNullTS(h, r.ThrottledUntil)
	writeHashNullInt64(h, r.CurrentRollIssue)
	writeHashNullString(h, r.CurrentRollResult)
	writeHashNullInt64(h, r.LastRollIssue)
	writeHashNullString(h, r.LastRollResult)
	writeHashNullString(h, r.Error)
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

func buildStatusRow(rollerID string, st *AutoRollStatus, ts, exportedAt time.Time) *StatusRow {
	errMsg := truncateUTF8(st.Error, maxBQErrorBytes)
	row := &StatusRow{
		RollerID:                    rollerID,
		Timestamp:                   ts.UTC(),
		ExportedAt:                  exportedAt,
		Status:                      st.Status,
		Mode:                        string(st.Mode),
		ParentName:                  st.ParentName,
		ChildName:                   st.ChildName,
		CurrentRollRev:              st.CurrentRollRev,
		LastRollRev:                 st.LastRollRev,
		NumFailedRolls:              int64(st.NumFailedRolls),
		NumNotRolledCommits:         int64(st.NumNotRolledCommits),
		LastSuccessfulRollTimestamp: nullBQTimestamp(st.LastSuccessfulRollTimestamp),
		Error:                       nullBQString(errMsg),
	}
	if st.ThrottledUntil > 0 {
		row.ThrottledUntil = nullBQTimestamp(time.Unix(st.ThrottledUntil, 0).UTC())
	}
	if st.CurrentRoll != nil && st.CurrentRoll.Issue != 0 {
		row.CurrentRollIssue = bigquery.NullInt64{Int64: st.CurrentRoll.Issue, Valid: true}
		row.CurrentRollResult = nullBQString(st.CurrentRoll.Result)
	}
	if st.LastRoll != nil && st.LastRoll.Issue != 0 {
		row.LastRollIssue = bigquery.NullInt64{Int64: st.LastRoll.Issue, Valid: true}
		row.LastRollResult = nullBQString(st.LastRoll.Result)
	}
	return row
}

func statusFromBQRow(sr *StatusRow) *AutoRollStatus {
	st := &AutoRollStatus{
		AutoRollMiniStatus: AutoRollMiniStatus{
			CurrentRollRev:      sr.CurrentRollRev,
			LastRollRev:         sr.LastRollRev,
			Mode:                modes.Mode(sr.Mode),
			NumFailedRolls:      int(sr.NumFailedRolls),
			NumNotRolledCommits: int(sr.NumNotRolledCommits),
			Timestamp:           sr.Timestamp.UTC(),
		},
		ParentName: sr.ParentName,
		ChildName:  sr.ChildName,
		Status:     sr.Status,
	}
	if sr.LastSuccessfulRollTimestamp.Valid {
		st.LastSuccessfulRollTimestamp = sr.LastSuccessfulRollTimestamp.Timestamp.UTC()
	}
	if sr.ThrottledUntil.Valid {
		st.ThrottledUntil = sr.ThrottledUntil.Timestamp.UTC().Unix()
	}
	if sr.Error.Valid {
		st.Error = sr.Error.StringVal
	}
	if sr.CurrentRollIssue.Valid {
		st.CurrentRoll = &autoroll.AutoRollIssue{
			Issue:  sr.CurrentRollIssue.Int64,
			Result: sr.CurrentRollResult.StringVal,
		}
	}
	if sr.LastRollIssue.Valid {
		st.LastRoll = &autoroll.AutoRollIssue{
			Issue:  sr.LastRollIssue.Int64,
			Result: sr.LastRollResult.StringVal,
		}
	}
	return st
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

func nullBQString(s string) bigquery.NullString {
	if s == "" {
		return bigquery.NullString{}
	}
	return bigquery.NullString{StringVal: s, Valid: true}
}
