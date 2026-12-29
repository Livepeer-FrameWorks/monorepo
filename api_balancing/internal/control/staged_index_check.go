package control

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"

	"frameworks/api_balancing/internal/database/foghorndb"
	"github.com/Livepeer-FrameWorks/monorepo/pkg/dtsh"
)

// maxStagedIndexBytes bounds the read of an uploaded index; Mist's index of a
// day-long recording stays well below it.
const maxStagedIndexBytes = 256 << 20

// storedIndexReadConcurrency is how many stored indexes a verification reads at once.
const storedIndexReadConcurrency = 8

// checkStagedIndex is the check sync completion applies to an uploaded index.
var checkStagedIndex = stagedIndexRefusal

// stagedIndexReadTimeout bounds one index read, whose object is at most
// maxStagedIndexBytes.
var stagedIndexReadTimeout = 2 * time.Minute

// readStagedIndex reads an uploaded index object from this cell's storage.
var readStagedIndex = func(ctx context.Context, key string) ([]byte, error) {
	if s3Client == nil {
		return nil, errors.New("media storage unavailable")
	}
	url, err := s3Client.GeneratePresignedGET(key, 5*time.Minute)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, stagedIndexReadTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("read staged index: HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxStagedIndexBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > maxStagedIndexBytes {
		return nil, errors.New("staged index exceeds the size limit")
	}
	return body, nil
}

// stagedIndexRefusal reads an uploaded index before it is published and
// reports why it cannot describe the artifact's stored media: it is no valid
// index, or its longest track ends away from the catalog duration (see
// IndexDurationMatches). "" means it may be published, also when the catalog
// has no duration to compare with. An error is a read that may succeed later.
func stagedIndexRefusal(ctx context.Context, hash, tenantID, stagingKey string) (string, error) {
	if db == nil {
		return "", nil
	}
	catalogMs, err := foghorndb.New(db).GetArtifactCatalogDurationMs(ctx, foghorndb.GetArtifactCatalogDurationMsParams{ArtifactHash: hash, TenantID: tenantID})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && catalogMs <= 0) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	body, err := readStagedIndex(ctx, stagingKey)
	if err != nil {
		return "", err
	}
	end, problem := indexEnd(body)
	if problem == "" && !IndexDurationMatches(end, catalogMs) {
		problem = fmt.Sprintf("uploaded index tracks end at %d ms, the stored media lasts %d ms", end, catalogMs)
	}
	return problem, nil
}

// indexEnd is where the longest track of an index ends, or why the bytes are
// no valid index.
func indexEnd(body []byte) (int64, string) {
	spans, err := dtsh.TrackSpans(body)
	if err != nil {
		return 0, "index is not valid: " + err.Error()
	}
	return dtsh.EndMs(spans), ""
}

// Kinds of stored index that do not describe their media.
const (
	StoredIndexUnreadable = "unreadable"
	StoredIndexDuration   = "duration"
	StoredIndexIdentity   = "identity"
)

// StoredIndexMismatch is a stored index that does not describe its media.
type StoredIndexMismatch struct {
	ArtifactHash, TenantID, ArtifactType string
	IndexEndMs, CatalogDurationMs        int64
	Kind, Reason                         string
	// What a rebuild of the index needs: the index that was read, the media it
	// must describe and the attempts already made.
	IndexKey, MediaKey, Format string
	SizeBytes, IndexVersion    int64
	RepairAttempts             int32
}

// StoredIndexVerification is one pass of VerifyStoredIndexes.
type StoredIndexVerification struct {
	Mismatches []StoredIndexMismatch
	// Next is the hash to continue after; "" when the pass reached the end.
	Next string
	// Verified counts the indexes read; Unread those storage did not return.
	Verified, Unread int
}

// storedIndexFinding is why the index bytes body do not describe media of
// the catalog duration whose identity the index was stored for, with where
// the index ends; kind "" when they do. A catalog without a duration only
// checks that the bytes are an index; an index stored before indexes recorded
// their media (indexMediaKey "") has no identity to compare.
func storedIndexFinding(body []byte, indexMediaKey, mediaKey string, catalogMs int64) (end int64, kind, reason string) {
	end, problem := indexEnd(body)
	switch {
	case problem != "":
		return 0, StoredIndexUnreadable, "stored " + problem
	case indexMediaKey != "" && indexMediaKey != mediaKey:
		return end, StoredIndexIdentity, fmt.Sprintf("stored index was built from media %s, the asset's media is %s", indexMediaKey, mediaKey)
	case catalogMs > 0 && !IndexDurationMatches(end, catalogMs):
		return end, StoredIndexDuration, fmt.Sprintf("stored index tracks end at %d ms, the media lasts %d ms", end, catalogMs)
	}
	return end, "", ""
}

// VerifyStoredIndexes reads up to limit stored indexes in hash order after
// afterHash and returns those that do not describe their media: unreadable as
// an index, built from another media object than the asset's, or with a
// longest track that ends away from the catalog duration. With onlyUnverified
// it reads only indexes not yet read against their current index, media and
// duration; with record it stores each finding (RecordStoredIndexVerification)
// so the next pass skips them and the repair pass and the storage audit see
// the bad ones. An index storage does not return is read again by a later
// pass.
func VerifyStoredIndexes(ctx context.Context, conn *sql.DB, afterHash string, limit int32, onlyUnverified, record bool) (StoredIndexVerification, error) {
	var out StoredIndexVerification
	q := foghorndb.New(conn)
	rows, err := q.ListStoredIndexesToVerify(ctx, foghorndb.ListStoredIndexesToVerifyParams{AfterHash: afterHash, BatchLimit: limit, OnlyUnverified: onlyUnverified})
	if err != nil {
		return out, err
	}
	// Each read is one object; a few run at once so an operator's pass of many
	// assets ends within its call deadline.
	results := make([]*StoredIndexMismatch, len(rows))
	read := make([]bool, len(rows))
	sem := make(chan struct{}, storedIndexReadConcurrency)
	var wg sync.WaitGroup
	for i, row := range rows {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			body, readErr := readStagedIndex(ctx, row.ActiveDtshKey.String)
			if readErr != nil {
				return
			}
			read[i] = true
			end, kind, reason := storedIndexFinding(body, row.IndexMediaKey, row.MediaKey, row.DurationMs)
			if kind == "" {
				return
			}
			results[i] = &StoredIndexMismatch{
				ArtifactHash: row.ArtifactHash, TenantID: row.TenantID, ArtifactType: row.ArtifactType,
				IndexEndMs: end, CatalogDurationMs: row.DurationMs, Kind: kind, Reason: reason,
				IndexKey: row.ActiveDtshKey.String, MediaKey: row.MediaKey, Format: row.Format,
				SizeBytes: row.SizeBytes, IndexVersion: row.DtshVersion, RepairAttempts: row.DtshRepairAttempts,
			}
		}()
	}
	wg.Wait()
	for i, row := range rows {
		out.Next = row.ArtifactHash
		if !read[i] {
			out.Unread++
			continue
		}
		out.Verified++
		kind, reason := "", ""
		if m := results[i]; m != nil {
			out.Mismatches = append(out.Mismatches, *m)
			kind, reason = m.Kind, m.Reason
		}
		if record {
			if _, err := q.RecordStoredIndexVerification(ctx, foghorndb.RecordStoredIndexVerificationParams{
				VerifiedFor: row.VerifiedFor, ProblemKind: kind, Problem: reason,
				ArtifactHash: row.ArtifactHash, TenantID: row.TenantID, IndexKey: row.ActiveDtshKey.String,
			}); err != nil {
				return out, fmt.Errorf("record stored index verification: %w", err)
			}
		}
	}
	if len(rows) < int(limit) {
		out.Next = ""
	}
	return out, nil
}

// StoredIndexProblem reads the stored index at key and returns where its
// longest track ends and why it does not describe the asset's media (see
// storedIndexFinding), "" when it does. An error is a read that may succeed
// later.
func StoredIndexProblem(ctx context.Context, key, indexMediaKey, mediaKey string, catalogMs int64) (int64, string, error) {
	body, err := readStagedIndex(ctx, key)
	if err != nil {
		return 0, "", err
	}
	end, _, reason := storedIndexFinding(body, indexMediaKey, mediaKey, catalogMs)
	return end, reason, nil
}
