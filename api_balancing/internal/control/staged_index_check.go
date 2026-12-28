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

// StoredIndexMismatch is a stored index that does not describe its media.
type StoredIndexMismatch struct {
	ArtifactHash, TenantID, ArtifactType string
	IndexEndMs, CatalogDurationMs        int64
	Reason                               string
}

// VerifyStoredIndexes reads up to limit stored indexes in hash order after
// afterHash and returns those whose longest track ends away from the catalog
// duration of their media, or that cannot be read as an index, with the hash
// to continue after and the number read. An empty next means the pass reached
// the end.
func VerifyStoredIndexes(ctx context.Context, conn *sql.DB, afterHash string, limit int32) (mismatches []StoredIndexMismatch, next string, verified int, err error) {
	rows, err := foghorndb.New(conn).ListStoredIndexesToVerify(ctx, foghorndb.ListStoredIndexesToVerifyParams{AfterHash: afterHash, BatchLimit: limit})
	if err != nil {
		return nil, "", 0, err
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
				// Storage may be briefly unreachable; the next pass reads it again.
				return
			}
			read[i] = true
			found := StoredIndexMismatch{ArtifactHash: row.ArtifactHash, TenantID: row.TenantID, ArtifactType: row.ArtifactType, CatalogDurationMs: row.DurationMs.Int64}
			end, problem := indexEnd(body)
			switch {
			case problem != "":
				found.Reason = "stored " + problem
			case !IndexDurationMatches(end, found.CatalogDurationMs):
				found.IndexEndMs = end
				found.Reason = fmt.Sprintf("stored index tracks end at %d ms, the media lasts %d ms", end, found.CatalogDurationMs)
			default:
				return
			}
			results[i] = &found
		}()
	}
	wg.Wait()
	for i, row := range rows {
		next = row.ArtifactHash
		if read[i] {
			verified++
		}
		if results[i] != nil {
			mismatches = append(mismatches, *results[i])
		}
	}
	if len(rows) < int(limit) {
		next = ""
	}
	return mismatches, next, verified, nil
}

// StoredIndexProblem reads the stored index at key and returns where its
// longest track ends and why it does not describe media of the catalog
// duration, "" when it does or the duration is unknown. An error is a read
// that may succeed later.
func StoredIndexProblem(ctx context.Context, key string, catalogMs int64) (int64, string, error) {
	body, err := readStagedIndex(ctx, key)
	if err != nil {
		return 0, "", err
	}
	end, problem := indexEnd(body)
	if problem != "" {
		return 0, "stored " + problem, nil
	}
	if catalogMs > 0 && !IndexDurationMatches(end, catalogMs) {
		return end, fmt.Sprintf("stored index tracks end at %d ms, the media lasts %d ms", end, catalogMs), nil
	}
	return end, "", nil
}
