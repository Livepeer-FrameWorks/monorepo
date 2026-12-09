package updater

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

// mistPackageList is the file list every MistServer release package carries:
// one "<sha256 lowercase hex><two spaces><path>" line per installed file,
// paths relative to the install root, links listed with the hash of their
// target, the list itself left out (MistServer scripts/package-manifest.sh).
var mistPackageList = filepath.Join("share", "mistserver", "SHA256SUMS")

// Proof states, as MistPackageProof.state carries them.
const (
	MistProofVerified   = "verified"
	MistProofMismatch   = "mismatch"
	MistProofNoList     = "no_list"
	MistProofUnreadable = "unreadable"
)

const mistProofNamedFailures = 10

var (
	latestMistProofMu sync.Mutex
	latestMistProof   *ipcpb.MistPackageProof
)

// ProveInstalledMist checks the installed MistServer against its package file
// list and keeps the result as the proof Helmsman reports. requestID names the
// update attempt or MistPackageProofRequest the check answers. The check waits
// for an install in this process and for any installer holding the install
// directory's lock, so it never reads a package half replaced; when ctx ends
// first, the proof is unreadable.
func ProveInstalledMist(ctx context.Context, requestID string) *ipcpb.MistPackageProof {
	componentInstallMu.Lock()
	defer componentInstallMu.Unlock()
	root := mistInstallRoot()
	var proof *ipcpb.MistPackageProof
	if info, err := os.Stat(root); err == nil && info.IsDir() {
		unlock, lockErr := lockInstallDir(ctx, root)
		if lockErr != nil {
			proof = &ipcpb.MistPackageProof{State: MistProofUnreadable, Failures: []string{"install lock: " + lockErr.Error()}}
		} else {
			proof = checkMistPackage(root)
			unlock()
		}
	} else {
		proof = checkMistPackage(root)
	}
	proof.RequestId = requestID
	proof.CheckedAtUnix = time.Now().Unix()
	latestMistProofMu.Lock()
	latestMistProof = proto.CloneOf(proof)
	latestMistProofMu.Unlock()
	return proof
}

// LatestMistPackageProof returns a copy of the newest proof, nil before the
// first check of this process.
func LatestMistPackageProof() *ipcpb.MistPackageProof {
	latestMistProofMu.Lock()
	defer latestMistProofMu.Unlock()
	if latestMistProof == nil {
		return nil
	}
	return proto.CloneOf(latestMistProof)
}

func resetMistPackageProofForTest() func() { return SetMistPackageProofForTest(nil) }

// SetMistPackageProofForTest makes proof the newest; the returned function
// undoes it.
func SetMistPackageProofForTest(proof *ipcpb.MistPackageProof) func() {
	latestMistProofMu.Lock()
	previous := latestMistProof
	latestMistProof = nil
	if proof != nil {
		latestMistProof = proto.CloneOf(proof)
	}
	latestMistProofMu.Unlock()
	return func() {
		latestMistProofMu.Lock()
		latestMistProof = previous
		latestMistProofMu.Unlock()
	}
}

// checkMistPackage reads root's file list and hashes every listed file. Only
// a list whose every line is well formed and names a path inside root can
// pass; files that are not listed are not part of the proof.
func checkMistPackage(root string) *ipcpb.MistPackageProof {
	proof := &ipcpb.MistPackageProof{Version: installedMistVersion(root), CheckedAtUnix: time.Now().Unix()}
	list, err := os.ReadFile(filepath.Join(root, mistPackageList))
	if errors.Is(err, os.ErrNotExist) {
		proof.State = MistProofNoList
		return proof
	}
	if err != nil {
		proof.State = MistProofUnreadable
		proof.Failures = []string{fmt.Sprintf("%s: %v", filepath.ToSlash(mistPackageList), err)}
		return proof
	}
	listSum := sha256.Sum256(list)
	proof.ListSha256 = hex.EncodeToString(listSum[:])
	entries, err := parseMistPackageList(list)
	if err != nil {
		proof.State = MistProofUnreadable
		proof.Failures = []string{fmt.Sprintf("%s: %v", filepath.ToSlash(mistPackageList), err)}
		return proof
	}
	mismatch, unreadable := false, false
	for _, entry := range entries {
		proof.FilesChecked++
		reason, missingOrChanged := checkMistPackageFile(root, entry)
		if reason == "" {
			continue
		}
		if missingOrChanged {
			mismatch = true
		} else {
			unreadable = true
		}
		proof.FilesFailed++
		if len(proof.Failures) < mistProofNamedFailures {
			proof.Failures = append(proof.Failures, entry.path+": "+reason)
		}
	}
	switch {
	case mismatch:
		proof.State = MistProofMismatch
	case unreadable:
		proof.State = MistProofUnreadable
	default:
		proof.State = MistProofVerified
	}
	return proof
}

type mistPackageEntry struct {
	sha256 string
	path   string
}

func parseMistPackageList(list []byte) ([]mistPackageEntry, error) {
	text := string(list)
	if text == "" {
		return nil, errors.New("lists no files")
	}
	text = strings.TrimSuffix(text, "\n")
	lines := strings.Split(text, "\n")
	entries := make([]mistPackageEntry, 0, len(lines))
	for i, line := range lines {
		hash, path, ok := strings.Cut(line, "  ")
		if !ok || len(hash) != sha256.Size*2 || !isLowerHex(hash) {
			return nil, fmt.Errorf("line %d is not \"<sha256>  <path>\"", i+1)
		}
		if path == "" || strings.ContainsRune(path, 0) || !filepath.IsLocal(filepath.FromSlash(path)) {
			return nil, fmt.Errorf("line %d names a path outside the install root", i+1)
		}
		entries = append(entries, mistPackageEntry{sha256: hash, path: path})
	}
	return entries, nil
}

func isLowerHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// checkMistPackageFile returns why entry does not match, and whether the file
// is missing or holds other content (rather than being unreadable). A link is
// followed, as the list hashes its target.
func checkMistPackageFile(root string, entry mistPackageEntry) (reason string, missingOrChanged bool) {
	file, err := os.Open(filepath.Join(root, filepath.FromSlash(entry.path)))
	if errors.Is(err, os.ErrNotExist) {
		return "missing", true
	}
	if err != nil {
		return err.Error(), false
	}
	defer func() { _ = file.Close() }()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return err.Error(), false
	}
	if got := hex.EncodeToString(hash.Sum(nil)); got != entry.sha256 {
		return "sha256 " + got + ", listed " + entry.sha256, true
	}
	return "", false
}

// installedMistVersion is the version in the install's manifest.json, which
// Helmsman and the Ansible role write; empty when it cannot be read.
func installedMistVersion(root string) string {
	raw, err := os.ReadFile(filepath.Join(root, "manifest.json"))
	if err != nil {
		return ""
	}
	var manifest struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &manifest) != nil {
		return ""
	}
	return strings.TrimSpace(manifest.Version)
}
