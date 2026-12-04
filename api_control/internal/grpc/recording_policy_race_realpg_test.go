//go:build schema_verify

package grpc

import (
	"context"
	"database/sql"
	"fmt"
	"testing"
	"time"

	"frameworks/api_control/internal/database/commodoredb"
	commodorepb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/commodore"
	"github.com/google/uuid"
	"github.com/sirupsen/logrus"
)

// The writers that copy a policy (recording registration, chapter minting,
// clip creation) race the policy changes. Each case holds one transaction open
// at a chosen point, starts the other, then lets the first commit. Row locks
// decide the outcome, and YugabyteDB implements them separately, so every case
// runs on both engines.
func TestRecordingPolicyConcurrentChanges_RealPG(t *testing.T) {
	testRecordingPolicyConcurrentChanges(t, startCommodoreRealPG(t))
}

func TestRecordingPolicyConcurrentChanges_RealYugabyte(t *testing.T) {
	testRecordingPolicyConcurrentChanges(t, startPlacementDeliveryYugabyte(t, "recording_policy_race"))
}

// raceBlockWait is how long a writer is given to reach the lock it should wait
// on before the holder commits. A writer that is not blocked finishes earlier.
const raceBlockWait = 2 * time.Second

type policyRace struct {
	t      *testing.T
	db     *sql.DB
	f      *policyFixture
	server *CommodoreServer
	stream string
}

func newPolicyRace(t *testing.T, db *sql.DB) *policyRace {
	f := newPolicyFixture(t, db)
	return &policyRace{t: t, db: db, f: f, server: &CommodoreServer{db: db, logger: logrus.New()}, stream: f.stream(f.tenantID, "s")}
}

func (r *policyRace) begin() *sql.Tx {
	r.t.Helper()
	tx, err := r.db.BeginTx(context.Background(), nil)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = tx.Rollback() })
	return tx
}

func (r *policyRace) commit(tx *sql.Tx, label string) {
	r.t.Helper()
	if err := tx.Commit(); err != nil {
		r.t.Fatalf("commit %s: %v", label, err)
	}
}

// async runs fn in its own goroutine and reports whether it finished within
// raceBlockWait, which shows whether it waited on the held transaction.
type pending struct {
	label string
	done  chan error
}

func (r *policyRace) async(label string, fn func(ctx context.Context) error) *pending {
	p := &pending{label: label, done: make(chan error, 1)}
	go func() { p.done <- fn(context.Background()) }()
	return p
}

func (r *policyRace) settle(p *pending) {
	r.t.Helper()
	select {
	case err := <-p.done:
		r.t.Logf("%s did not wait (finished before the holder committed): err=%v", p.label, err)
		p.done <- err
	case <-time.After(raceBlockWait):
		r.t.Logf("%s is waiting", p.label)
	}
}

func (r *policyRace) wait(p *pending) {
	r.t.Helper()
	select {
	case err := <-p.done:
		if err != nil {
			r.t.Fatalf("%s: %v", p.label, err)
		}
	case <-time.After(90 * time.Second):
		r.t.Fatalf("%s did not finish", p.label)
	}
}

func (r *policyRace) changeStream(ctx context.Context, tx *sql.Tx, value playbackPolicyValue, apply bool) error {
	_, _, err := changeStreamPlaybackPolicy(ctx, tx, r.f.tenantID, r.stream, value, apply)
	return err
}

func (r *policyRace) inTx(fn func(ctx context.Context, tx *sql.Tx) error) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		tx, err := r.db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if err = fn(ctx, tx); err != nil {
			_ = tx.Rollback()
			return err
		}
		return tx.Commit()
	}
}

func (r *policyRace) changeStreamAsync(value playbackPolicyValue, apply bool) *pending {
	return r.async("stream change", r.inTx(func(ctx context.Context, tx *sql.Tx) error { return r.changeStream(ctx, tx, value, apply) }))
}

func (r *policyRace) changeRecordingAsync(hash string, value playbackPolicyValue) *pending {
	return r.async("recording change", r.inTx(func(ctx context.Context, tx *sql.Tx) error {
		_, _, err := changeRecordingPlaybackPolicy(ctx, tx, r.f.tenantID, hash, value)
		return err
	}))
}

func (r *policyRace) capturing(suffix string) string {
	return r.f.recording(r.f.tenantID, r.stream, suffix, recordingSeed{status: validString("recording"), ready: true})
}

func (r *policyRace) mintAsync(dvrHash, chapterHash string) *pending {
	return r.async("chapter mint", func(ctx context.Context) error {
		_, err := r.server.MintChapterPlaybackID(serviceCtx(), &commodorepb.MintChapterPlaybackIDRequest{
			ChapterId: chapterHash + "-id", TenantId: r.f.tenantID, ArtifactHash: chapterHash, UserId: r.f.userID, DvrHash: dvrHash,
		})
		return err
	})
}

// holdFreshChapterInsert starts a transaction holding an uncommitted row with
// the chapter's vod_hash, so a mint of that chapter waits at its insert after
// taking its parent locks. Rolling it back lets the mint finish.
func (r *policyRace) holdFreshChapterInsert(chapterHash string) *sql.Tx {
	tx := r.begin()
	if _, err := tx.ExecContext(context.Background(), `INSERT INTO commodore.vod_assets (tenant_id, user_id, vod_hash, internal_name, playback_id, filename)
VALUES ($1, $2, $3::text, $3::text || '-hold', $3::text || '-hold', 'hold.mkv')`, r.f.tenantID, r.f.userID, chapterHash); err != nil {
		r.t.Fatal(err)
	}
	return tx
}

// holdExistingChapterRow locks an existing chapter row, so a re-mint waits at
// its upsert after taking its parent locks.
func (r *policyRace) holdExistingChapterRow(chapterHash string) *sql.Tx {
	tx := r.begin()
	var id string
	if err := tx.QueryRowContext(context.Background(), `SELECT id::text FROM commodore.vod_assets WHERE vod_hash = $1 FOR UPDATE`, chapterHash).Scan(&id); err != nil {
		r.t.Fatal(err)
	}
	return tx
}

func (r *policyRace) registerRecording(ctx context.Context, tx *sql.Tx, hash string) error {
	if err := fenceParentStreamLive(ctx, tx, r.f.tenantID, r.stream); err != nil {
		return err
	}
	return commodoredb.New(tx).InsertDVRRegistration(ctx, commodoredb.InsertDVRRegistrationParams{
		ID: uuid.NewString(), TenantID: r.f.tenantID, UserID: r.f.userID, StreamID: r.stream, DvrHash: hash,
		InternalName: hash + "-in", PlaybackID: hash + "-pb", StreamInternalName: r.f.name("s-in"),
	})
}

func (r *policyRace) clipMutator(suffix string) (creationIntentRow, func(context.Context, *sql.Tx) error) {
	row, payload := clipIntent(r.t, r.db, r.f, r.stream, suffix)
	return row, clipCatalogRowMutator(row, payload, 1000, 2000)
}

func (r *policyRace) expect(table, hash, label string, want policyState) {
	r.t.Helper()
	expectPolicy(r.t, r.db, table, hash, label, want)
}

func testRecordingPolicyConcurrentChanges(t *testing.T, db *sql.DB) {
	for _, apply := range []bool{false, true} {
		suffix := fmt.Sprintf(" (apply=%v)", apply)

		t.Run("mint while a stream change is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			recording := r.capturing("r")
			chapter := r.f.name("c")
			change := r.begin()
			if err := r.changeStream(context.Background(), change, valueB, apply); err != nil {
				t.Fatal(err)
			}
			mint := r.mintAsync(recording, chapter)
			r.settle(mint)
			r.commit(change, "stream change")
			r.wait(mint)
			r.expect("dvr_recordings", recording, "recording", policyB)
			r.expect("vod_assets", chapter, "chapter minted during the change", policyB)
		})

		t.Run("stream change while a mint is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			recording := r.capturing("r")
			chapter := r.f.name("c")
			hold := r.holdFreshChapterInsert(chapter)
			mint := r.mintAsync(recording, chapter)
			r.settle(mint)
			change := r.changeStreamAsync(valueB, apply)
			r.settle(change)
			if err := hold.Rollback(); err != nil {
				t.Fatal(err)
			}
			r.wait(mint)
			r.wait(change)
			r.expect("dvr_recordings", recording, "recording", policyB)
			r.expect("vod_assets", chapter, "chapter minted before the change", policyB)
		})

		t.Run("register while a stream change is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			hash := r.f.name("r")
			change := r.begin()
			if err := r.changeStream(context.Background(), change, valueB, apply); err != nil {
				t.Fatal(err)
			}
			register := r.async("registration", r.inTx(func(ctx context.Context, tx *sql.Tx) error { return r.registerRecording(ctx, tx, hash) }))
			r.settle(register)
			r.commit(change, "stream change")
			r.wait(register)
			r.expect("dvr_recordings", hash, "recording registered during the change", policyB)
		})

		t.Run("stream change while a registration is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			hash := r.f.name("r")
			register := r.begin()
			if err := r.registerRecording(context.Background(), register, hash); err != nil {
				t.Fatal(err)
			}
			change := r.changeStreamAsync(valueB, apply)
			r.settle(change)
			r.commit(register, "registration")
			r.wait(change)
			r.expect("dvr_recordings", hash, "recording registered before the change", policyB)
		})

		t.Run("clip while a stream change is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			row, mutate := r.clipMutator("k")
			change := r.begin()
			if err := r.changeStream(context.Background(), change, valueB, apply); err != nil {
				t.Fatal(err)
			}
			clip := r.async("clip convergence", func(ctx context.Context) error { return r.server.commitCreationIntent(ctx, row, "", mutate) })
			r.settle(clip)
			r.commit(change, "stream change")
			r.wait(clip)
			r.expect("clips", row.artifactHash, "clip created during the change", policyB)
		})

		t.Run("stream change while a clip is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			row, mutate := r.clipMutator("k")
			clip := r.begin()
			if err := mutate(context.Background(), clip); err != nil {
				t.Fatal(err)
			}
			change := r.changeStreamAsync(valueB, apply)
			r.settle(change)
			r.commit(clip, "clip")
			r.wait(change)
			// A clip that committed first is existing media: only apply_to_existing changes it.
			want := policyA
			if apply {
				want = policyB
			}
			r.expect("clips", row.artifactHash, "clip created before the change", want)
		})

		t.Run("recording change while a stream change is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			recording := r.capturing("r")
			chapter := r.f.chapter(r.f.tenantID, r.stream, recording, "c", "", false)
			change := r.begin()
			if err := r.changeStream(context.Background(), change, valueB, apply); err != nil {
				t.Fatal(err)
			}
			single := r.changeRecordingAsync(recording, valueC)
			r.settle(single)
			r.commit(change, "stream change")
			r.wait(single)
			r.expect("dvr_recordings", recording, "recording", policyC)
			r.expect("vod_assets", chapter, "chapter", policyC)
		})

		t.Run("stream change while a recording change is held"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			recording := r.capturing("r")
			chapter := r.f.chapter(r.f.tenantID, r.stream, recording, "c", "", false)
			single := r.begin()
			if _, _, err := changeRecordingPlaybackPolicy(context.Background(), single, r.f.tenantID, recording, valueC); err != nil {
				t.Fatal(err)
			}
			change := r.changeStreamAsync(valueB, apply)
			r.settle(change)
			r.commit(single, "recording change")
			r.wait(change)
			r.expect("dvr_recordings", recording, "recording", policyB)
			r.expect("vod_assets", chapter, "chapter", policyB)
		})

		t.Run("mint and stream change while the recording moves to stopping"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			recording := r.capturing("r")
			chapter := r.f.name("c")
			projection := r.begin()
			if _, err := projection.ExecContext(context.Background(), `UPDATE commodore.dvr_recordings SET lifecycle_status = 'stopping' WHERE dvr_hash = $1`, recording); err != nil {
				t.Fatal(err)
			}
			mint := r.mintAsync(recording, chapter)
			r.settle(mint)
			change := r.changeStreamAsync(valueB, apply)
			r.settle(change)
			r.commit(projection, "stopping projection")
			r.wait(mint)
			r.wait(change)
			r.f.exec(`UPDATE commodore.dvr_recordings SET lifecycle_status = 'finalizing', ended_at = NOW() WHERE dvr_hash = $1`, recording)
			r.expect("dvr_recordings", recording, "recording that was still stopping", policyB)
			r.expect("vod_assets", chapter, "its chapter", policyB)
		})

		t.Run("mint and stream change while the recording moves to finalizing"+suffix, func(t *testing.T) {
			r := newPolicyRace(t, db)
			recording := r.capturing("r")
			chapter := r.f.name("c")
			projection := r.begin()
			if _, err := projection.ExecContext(context.Background(), `UPDATE commodore.dvr_recordings SET lifecycle_status = 'finalizing', ended_at = NOW() WHERE dvr_hash = $1`, recording); err != nil {
				t.Fatal(err)
			}
			mint := r.mintAsync(recording, chapter)
			r.settle(mint)
			change := r.changeStreamAsync(valueB, apply)
			r.settle(change)
			r.commit(projection, "finalizing projection")
			r.wait(mint)
			r.wait(change)
			want := policyA
			if apply {
				want = policyB
			}
			r.expect("dvr_recordings", recording, "recording that ended first", want)
			r.expect("vod_assets", chapter, "its chapter", want)
		})
	}

	t.Run("mint while a recording change is held", func(t *testing.T) {
		r := newPolicyRace(t, db)
		recording := r.f.recording(r.f.tenantID, r.stream, "r", recordingSeed{status: validString("completed"), ended: true, ready: true})
		chapter := r.f.name("c")
		single := r.begin()
		if _, _, err := changeRecordingPlaybackPolicy(context.Background(), single, r.f.tenantID, recording, valueC); err != nil {
			t.Fatal(err)
		}
		mint := r.mintAsync(recording, chapter)
		r.settle(mint)
		r.commit(single, "recording change")
		r.wait(mint)
		r.expect("dvr_recordings", recording, "recording", policyC)
		r.expect("vod_assets", chapter, "chapter minted during the recording change", policyC)
	})

	t.Run("recording change while a mint is held", func(t *testing.T) {
		r := newPolicyRace(t, db)
		recording := r.f.recording(r.f.tenantID, r.stream, "r", recordingSeed{status: validString("completed"), ended: true, ready: true})
		chapter := r.f.name("c")
		hold := r.holdFreshChapterInsert(chapter)
		mint := r.mintAsync(recording, chapter)
		r.settle(mint)
		single := r.changeRecordingAsync(recording, valueC)
		r.settle(single)
		if err := hold.Rollback(); err != nil {
			t.Fatal(err)
		}
		r.wait(mint)
		r.wait(single)
		r.expect("dvr_recordings", recording, "recording", policyC)
		r.expect("vod_assets", chapter, "chapter minted before the recording change", policyC)
	})

	// An unlinked chapter row (minted before chapters were linked) that is
	// minted again links it to its ended recording. A stream change that runs
	// meanwhile must not treat it as unlinked and give it the stream's policy.
	t.Run("stream change while an unlinked chapter of an ended recording is minted again", func(t *testing.T) {
		r := newPolicyRace(t, db)
		recording := r.f.recording(r.f.tenantID, r.stream, "r", recordingSeed{status: validString("completed"), ended: true, ready: true})
		chapter := r.f.chapter(r.f.tenantID, r.stream, "", "c", "", false)
		hold := r.holdExistingChapterRow(chapter)
		mint := r.mintAsync(recording, chapter)
		r.settle(mint)
		change := r.changeStreamAsync(valueB, false)
		r.settle(change)
		r.commit(hold, "row holder")
		r.wait(mint)
		r.wait(change)
		r.expect("dvr_recordings", recording, "ended recording", policyA)
		r.expect("vod_assets", chapter, "chapter linked to the ended recording", policyA)
	})
}
