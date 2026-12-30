package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"

	foghornpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/foghorn"
	"golang.org/x/sync/errgroup"
)

// keyframe is one key frame of a source's main video: its PTS in ms of the
// source's own timeline and the MD5 of its decoded picture. Decoded pictures
// compare equal across containers and bitstream framings, so a stored segment
// and a file remuxed from the same recording hash alike.
type keyframe struct {
	PtsMs int64
	Hash  string
}

// storedSegmentProbes bounds how many stored segments are read at once.
const storedSegmentProbes = 4

// errNoStoredObject is storage's answer that a stored copy's object does not
// exist (HTTP 404, as S3 answers NoSuchKey): a ledger row may still name a
// copy reclaimed or lost after it was read.
var errNoStoredObject = errors.New("storage has no object for this copy")

// storedObjectExists asks storage for the first byte of a copy's object with
// its presigned GET. Only a 404 means no object; any other failure is an
// error.
func storedObjectExists(ctx context.Context, url string) error {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, http.NoBody)
	if err != nil {
		return err
	}
	request.Header.Set("Range", "bytes=0-0")
	client := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	response, err := client.Do(request)
	if err != nil {
		return fmt.Errorf("read %s: %w", redactURL(url), redactedError{err})
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<16)) //nolint:errcheck // drained only to reuse the connection
	switch response.StatusCode {
	case http.StatusNotFound:
		return errNoStoredObject
	case http.StatusOK, http.StatusPartialContent:
		return nil
	default:
		return fmt.Errorf("read %s: storage answered %s", redactURL(url), response.Status)
	}
}

// probeKeyframes decodes only the key frames of a source's main video and
// hashes each picture. A stored copy (an http source) storage has no object
// for answers errNoStoredObject.
var probeKeyframes = func(ctx context.Context, source string) ([]keyframe, error) {
	target, err := mediaTarget(source)
	if err != nil {
		return nil, err
	}
	if strings.HasPrefix(source, "https://") || strings.HasPrefix(source, "http://") {
		if err = storedObjectExists(ctx, source); err != nil {
			return nil, err
		}
	}
	out, err := exec.CommandContext(ctx, "ffmpeg", "-v", "error", "-nostdin", "-protocol_whitelist", mediaProtocols(source),
		"-skip_frame", "nokey", "-copyts", "-i", target, "-map", "0:v:0", "-fps_mode", "passthrough",
		"-enc_time_base:v", "demux", "-f", "framemd5", "-").Output()
	if err != nil {
		return nil, fmt.Errorf("ffmpeg could not read the key frames of %s: %w", redactURL(source), probeFailure(err))
	}
	return keyframesFromFrameMD5(string(out))
}

// keyframesFromFrameMD5 parses ffmpeg's framemd5 output: a "#tb 0: num/den"
// header, then "stream, dts, pts, duration, size, hash" per frame.
func keyframesFromFrameMD5(out string) ([]keyframe, error) {
	num, den := int64(0), int64(0)
	var frames []keyframe
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if tb, ok := strings.CutPrefix(line, "#tb 0:"); ok {
			n, d, _ := strings.Cut(strings.TrimSpace(tb), "/")
			num, _ = strconv.ParseInt(n, 10, 64) //nolint:errcheck // a bad header leaves num 0 and fails below
			den, _ = strconv.ParseInt(d, 10, 64) //nolint:errcheck // as above
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) != 6 || strings.TrimSpace(fields[0]) != "0" {
			continue
		}
		pts, err := strconv.ParseInt(strings.TrimSpace(fields[2]), 10, 64)
		if err != nil {
			continue
		}
		if num <= 0 || den <= 0 {
			return nil, fmt.Errorf("framemd5 output has no time base")
		}
		frames = append(frames, keyframe{PtsMs: (pts*num*1000 + den/2) / den, Hash: strings.TrimSpace(fields[5])})
	}
	sort.Slice(frames, func(a, b int) bool { return frames[a].PtsMs < frames[b].PtsMs })
	return frames, nil
}

// storedRowContent is a stored segment's key frames on the ledger timeline:
// its first key frame starts its row.
type storedRowContent struct {
	name   string
	frames []keyframe
}

func ledgerKeyframes(row *foghornpb.DVRSegmentRepairRow, frames []keyframe) storedRowContent {
	out := storedRowContent{name: row.GetSegmentName()}
	if len(frames) == 0 {
		return out
	}
	base := frames[0].PtsMs
	for _, f := range frames {
		out.frames = append(out.frames, keyframe{PtsMs: row.GetMediaStartMs() + f.PtsMs - base, Hash: f.Hash})
	}
	return out
}

// contentAt reports whether every key frame of a stored segment is in the
// file, with the same picture, at its ledger time less offsetMs (ledger ms
// minus file ms).
func contentAt(file []keyframe, row storedRowContent, offsetMs int64) bool {
	if len(row.frames) == 0 {
		return false
	}
	for _, k := range row.frames {
		at := k.PtsMs - offsetMs
		i := sort.Search(len(file), func(i int) bool { return file[i].PtsMs >= at-spliceToleranceMs })
		found := false
		for ; i < len(file) && file[i].PtsMs <= at+spliceToleranceMs; i++ {
			if file[i].Hash == k.Hash {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// contentOffsets lists every offset at which a stored segment's content is in
// the file.
func contentOffsets(file []keyframe, row storedRowContent) []int64 {
	if len(row.frames) == 0 {
		return nil
	}
	var out []int64
	for _, f := range file {
		if f.Hash != row.frames[0].Hash {
			continue
		}
		offset := row.frames[0].PtsMs - f.PtsMs
		if len(out) > 0 && offset-out[len(out)-1] <= spliceToleranceMs && out[len(out)-1]-offset <= spliceToleranceMs {
			continue
		}
		if contentAt(file, row, offset) {
			out = append(out, offset)
		}
	}
	return out
}

// contentProof is where a file sits on the ledger by the content of the
// chapter's stored segments, and which of them it holds there.
type contentProof struct {
	offsetMs int64
	held     map[string]bool
	// reason says why no place is proven; empty when one is.
	reason string
}

// proveByContent places a file on the ledger by the stored segments whose
// content is in it at exactly one place. Every such segment must name the
// same place: two that disagree mean the file's timeline jumps, and nothing
// is proven. A stored segment is held only when its content is in the file
// at the proven place.
func proveByContent(file []keyframe, stored []storedRowContent) contentProof {
	var placedBy string
	var offset int64
	for _, row := range stored {
		offsets := contentOffsets(file, row)
		if len(offsets) != 1 {
			continue
		}
		if placedBy == "" {
			placedBy, offset = row.name, offsets[0]
			continue
		}
		if d := offsets[0] - offset; d > spliceToleranceMs || d < -spliceToleranceMs {
			return contentProof{reason: fmt.Sprintf("stored segments %s and %s are in the restored media at different places", placedBy, row.name)}
		}
	}
	if placedBy == "" {
		names := make([]string, 0, len(stored))
		for _, row := range stored {
			names = append(names, row.name)
		}
		return contentProof{reason: fmt.Sprintf("the content of no stored segment (%s) is at one place in the restored media", strings.Join(names, ", "))}
	}
	proof := contentProof{offsetMs: offset, held: map[string]bool{}}
	for _, row := range stored {
		if contentAt(file, row, offset) {
			proof.held[row.name] = true
		}
	}
	return proof
}

// filePlacement is where a restored file sits on a chapter's ledger and the
// rows it holds; reason says why nothing is proven.
type filePlacement struct {
	offsetMs int64
	covered  []string
	reason   string
	// noObject lists the rows whose stored copy storage has no object for:
	// none is named, as if it had no copy.
	noObject []string
	// uncompared lists the rows the file covers by its timestamps that have
	// no stored copy to compare and whose copies are not gone for good
	// (pending, failed or lost): none is named, so a copy that arrives later
	// is compared before it counts as held.
	uncompared []string
}

// byTimestamps names, of the rows a file covers at offset by its timestamps
// (coveredLedgerRows), those whose copies are gone for good (reclaimed): a
// wrong name there deletes nothing, now or later. Any other row without a
// compared copy is returned as uncompared.
func byTimestamps(tracks [][]mediaSpan, rows []*foghornpb.DVRSegmentRepairRow, offset int64, leads func(string) []int64, skip func(string) bool) (named, uncompared []string) {
	reclaimed := map[string]bool{}
	for _, r := range rows {
		reclaimed[r.GetSegmentName()] = r.GetReclaimed()
	}
	for _, name := range coveredLedgerRows(tracks, rows, offset, leads) {
		switch {
		case skip(name):
		case reclaimed[name]:
			named = append(named, name)
		default:
			uncompared = append(uncompared, name)
		}
	}
	return named, uncompared
}

// placeRestoredFile proves where a restored file (source, probed as tracks)
// sits on the chapter's ledger and names the rows it holds. A row with a
// stored copy is named only when that copy's content is in the file at its
// place, so no copy is ever reclaimed on timestamps alone; a row without one
// only when its copies are gone for good (byTimestamps). A row whose copy
// storage has no object for (errNoStoredObject) is compared with nothing and
// not named; any other failure to read a copy fails the placement. The place itself
// comes from that content; only a chapter without any stored copy, or whose
// copies storage has no object for, is placed by timestamps
// (fileLedgerOffset). placed holds the picture lead a rebuild gave each copy
// it spliced in (chapterSplice.placedLeads); such a copy is compared there,
// any other read copy at its own probed lead.
func placeRestoredFile(ctx context.Context, source string, tracks [][]mediaSpan, rows []*foghornpb.DVRSegmentRepairRow, placed map[string]int64) (filePlacement, error) {
	var stored []*foghornpb.DVRSegmentRepairRow
	for _, r := range rows {
		if r.GetDownloadUrl() != "" {
			stored = append(stored, r)
		}
	}
	if len(stored) == 0 {
		offset, ok := fileLedgerOffset(tracks[0], rows)
		if !ok {
			return filePlacement{reason: "the chapter has no stored segment to compare with, and the restored media's timestamps fit its ledger at more than one place or none"}, nil
		}
		placement := filePlacement{offsetMs: offset}
		placement.covered, placement.uncompared = byTimestamps(tracks, rows, offset, noLead, func(string) bool { return false })
		return placement, nil
	}
	file, err := probeKeyframes(ctx, source)
	if err != nil {
		return filePlacement{}, err
	}
	contents := make([]storedRowContent, len(stored))
	copyLeads := make([]int64, len(stored))
	missing := make([]bool, len(stored))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(storedSegmentProbes)
	for i, r := range stored {
		g.Go(func() error {
			frames, probeErr := probeKeyframes(gctx, r.GetDownloadUrl())
			if errors.Is(probeErr, errNoStoredObject) {
				missing[i] = true
				return nil
			}
			if probeErr != nil {
				return fmt.Errorf("stored segment %s: %w", r.GetSegmentName(), probeErr)
			}
			// The finalize puts a segment's earliest packet at its row's
			// start, so its first picture follows by its picture lead.
			lead, ok := placed[r.GetSegmentName()]
			if !ok {
				pictures, leadErr := probeSegmentPictures(gctx, r.GetDownloadUrl())
				if leadErr != nil {
					return fmt.Errorf("stored segment %s: %w", r.GetSegmentName(), leadErr)
				}
				lead = pictures.LeadMs
			}
			copyLeads[i] = lead
			contents[i] = ledgerKeyframes(&foghornpb.DVRSegmentRepairRow{SegmentName: r.GetSegmentName(), MediaStartMs: r.GetMediaStartMs() + lead}, frames)
			return nil
		})
	}
	if err = g.Wait(); err != nil {
		return filePlacement{}, err
	}
	var noObject []string
	compared := contents[:0:0]
	for i, r := range stored {
		if missing[i] {
			noObject = append(noObject, r.GetSegmentName())
			continue
		}
		compared = append(compared, contents[i])
	}
	// With no object left for any copy nothing deletable remains: the file is
	// placed by timestamps, and the rows without an object stay lacking.
	if len(compared) == 0 {
		offset, ok := fileLedgerOffset(tracks[0], rows)
		if !ok {
			return filePlacement{noObject: noObject, reason: "storage has no object for any of the chapter's stored segments, and the restored media's timestamps fit its ledger at more than one place or none"}, nil
		}
		placement := filePlacement{offsetMs: offset, noObject: noObject}
		placement.covered, placement.uncompared = byTimestamps(tracks, rows, offset, noLead, func(name string) bool { return slices.Contains(noObject, name) })
		return placement, nil
	}
	proof := proveByContent(file, compared)
	if proof.reason != "" {
		return filePlacement{noObject: noObject, reason: proof.reason}, nil
	}
	placement := filePlacement{offsetMs: proof.offsetMs, noObject: noObject}
	storedNames := map[string]bool{}
	probed := map[string]int64{}
	for i, r := range stored {
		storedNames[r.GetSegmentName()] = true
		if !missing[i] {
			probed[r.GetSegmentName()] = copyLeads[i]
		}
	}
	// A row whose copy was read is compared at that copy's own lead. Any
	// other row must be covered both without a lead and at the lead its
	// chapter's copies share, so an assumed lead never makes it held.
	shared := sharedLead(probed)
	leads := func(name string) []int64 {
		if lead, ok := probed[name]; ok {
			return []int64{lead}
		}
		return []int64{0, shared}
	}
	for _, name := range coveredLedgerRows(tracks, rows, proof.offsetMs, leads) {
		if storedNames[name] && proof.held[name] {
			placement.covered = append(placement.covered, name)
		}
	}
	named, uncompared := byTimestamps(tracks, rows, proof.offsetMs, leads, func(name string) bool { return storedNames[name] })
	placement.covered = append(placement.covered, named...)
	placement.uncompared = uncompared
	slices.SortFunc(placement.covered, func(a, b string) int { return ledgerOrder(rows, a) - ledgerOrder(rows, b) })
	return placement, nil
}

// sharedLead is the picture lead most of the read copies have, the smallest
// on a tie, or 0 without any.
func sharedLead(probed map[string]int64) int64 {
	counts := map[int64]int{}
	var best int64
	for _, lead := range probed {
		counts[lead]++
	}
	for lead, n := range counts {
		if n > counts[best] || (n == counts[best] && lead < best) {
			best = lead
		}
	}
	return best
}

// writeNoObject names the rows whose stored copy storage has no object for.
func writeNoObject(w io.Writer, chapterID string, rows []string) {
	if len(rows) > 0 {
		_, _ = fmt.Fprintf(w, "Chapter %s: storage has no object for the stored copies of %s; they are not compared and stay lacking\n",
			chapterID, strings.Join(rows, ", "))
	}
}

// ledgerOrder is the index of a row in the chapter's ledger.
func ledgerOrder(rows []*foghornpb.DVRSegmentRepairRow, name string) int {
	return slices.IndexFunc(rows, func(r *foghornpb.DVRSegmentRepairRow) bool { return r.GetSegmentName() == name })
}
