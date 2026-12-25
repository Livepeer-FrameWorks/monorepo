package config

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	"frameworks/api_sidecar/internal/appconfig"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
	ipcpb "github.com/Livepeer-FrameWorks/monorepo/pkg/proto/ipc"
	"google.golang.org/protobuf/proto"
)

const blockedAddressesFilename = "blocked-addresses.pb"

// blockedAddresses is Foghorn's list of addresses that push targets and pull
// sources must not reach, sorted and without duplicates.
var blockedAddresses atomic.Pointer[[]string]

// ApplyBlockedAddresses replaces the list, keeps it for the next start and
// writes it to Mist's stream templates.
func ApplyBlockedAddresses(update *ipcpb.BlockedAddresses, logger logging.Logger) {
	if update == nil {
		return
	}
	storeBlockedAddresses(update.GetAddresses(), logger)
	if err := persistBlockedAddresses(update); err != nil {
		logger.WithError(err).Warn("Blocked addresses apply now but were not kept for the next start")
	}
	if manager != nil {
		go manager.repairConfigDrift()
	}
}

// BlockedAddress reports whether host is an address on the list.
func BlockedAddress(host string) bool {
	list := blockedAddresses.Load()
	if list == nil {
		return false
	}
	address, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	_, found := slices.BinarySearch(*list, address.Unmap().String())
	return found
}

// storeBlockedAddresses skips an entry that is no address, because Mist refuses
// every push and every pull source when its list has one.
func storeBlockedAddresses(addresses []string, logger logging.Logger) {
	list := make([]string, 0, len(addresses))
	for _, raw := range addresses {
		address, err := netip.ParseAddr(raw)
		if err != nil || address.Zone() != "" {
			logger.WithField("entry", raw).Warn("Skipping a blocked address that is no IP address")
			continue
		}
		list = append(list, address.Unmap().String())
	}
	slices.Sort(list)
	list = slices.Compact(list)
	blockedAddresses.Store(&list)
}

// withBlockedAddresses adds the list to the operator's denied ranges.
func withBlockedAddresses(deniedCIDRs string) string {
	entries := []string{}
	if denied := strings.TrimSpace(deniedCIDRs); denied != "" {
		entries = append(entries, denied)
	}
	if list := blockedAddresses.Load(); list != nil {
		entries = append(entries, *list...)
	}
	return strings.Join(entries, ",")
}

func persistBlockedAddresses(update *ipcpb.BlockedAddresses) error {
	root := strings.TrimSpace(appconfig.StateDir())
	if root == "" {
		return nil
	}
	encoded, err := proto.Marshal(update)
	if err != nil {
		return fmt.Errorf("encode blocked addresses: %w", err)
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return fmt.Errorf("create state directory: %w", err)
	}
	return atomicWriteFile(filepath.Join(root, blockedAddressesFilename), encoded, 0o600)
}

// loadBlockedAddresses restores the list of the last run, so that a restart does
// not take it out of Mist's templates before Foghorn sends it again.
func loadBlockedAddresses(logger logging.Logger) {
	root := strings.TrimSpace(appconfig.StateDir())
	if root == "" {
		return
	}
	encoded, err := os.ReadFile(filepath.Join(root, blockedAddressesFilename))
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	update := &ipcpb.BlockedAddresses{}
	if err == nil {
		err = proto.Unmarshal(encoded, update)
	}
	if err != nil {
		logger.WithError(err).Error("Blocked addresses of the last run cannot be read; waiting for Foghorn's list")
		return
	}
	storeBlockedAddresses(update.GetAddresses(), logger)
}
