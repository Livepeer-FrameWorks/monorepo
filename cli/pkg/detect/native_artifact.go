package detect

import (
	"context"
	"encoding/hex"
	"strings"
)

type NativeArtifactObservation struct {
	ExecutableSHA256 string `json:"running_executable_sha256,omitempty"`
	InstallIdentity  string `json:"verified_install_identity,omitempty"`
}

// ObserveNativeArtifact hashes the executable the service process is actually
// running. A sentinel identifies that executable only when the install receipt
// matches its checksum and exactly one sentinel remains beside the file.
func (d *Detector) ObserveNativeArtifact(ctx context.Context, name string) (NativeArtifactObservation, error) {
	command := "set -- " + shellQuote("frameworks-"+name+".service") + " " + shellQuote(name+".service") + "\n" + nativeArtifactProbe
	_, stdout, _, err := d.runSSH(ctx, command)
	var observation NativeArtifactObservation
	for _, line := range strings.Split(stdout, "\n") {
		key, value, _ := strings.Cut(strings.TrimSpace(line), "=")
		if digest, decodeErr := hex.DecodeString(value); decodeErr != nil || len(digest) != 32 {
			continue
		}
		switch key {
		case "running":
			observation.ExecutableSHA256 = value
		case "identity":
			observation.InstallIdentity = value
		}
	}
	return observation, err
}

const nativeArtifactProbe = `
for unit in "$@"; do
  pid=$(systemctl show -p MainPID --value "$unit" 2>/dev/null)
  case "$pid" in ''|0|*[!0-9]*) continue ;; esac
  exe=/proc/$pid/exe
  file=$(readlink "$exe" 2>/dev/null || sudo -n readlink "$exe" 2>/dev/null) || exit 0
  case "$file" in /*) ;; *) exit 0 ;; esac
  hash=$(nice -n 19 sha256sum "$exe" 2>/dev/null || sudo -n nice -n 19 sha256sum "$exe" 2>/dev/null) || exit 0
  hash=${hash%% *}
  [ "$pid" = "$(systemctl show -p MainPID --value "$unit" 2>/dev/null)" ] || exit 0
  printf 'running=%s\n' "$hash"
  case "$file" in *' (deleted)') exit 0 ;; esac
  [ "$exe" -ef "$file" ] || sudo -n test "$exe" -ef "$file" || exit 0
  cd "${file%/*}" 2>/dev/null || exit 0
  [ "$hash" = "$(cat .binary-sha256 2>/dev/null)" ] || exit 0
  set -- .installed-*
  [ "$#" -eq 1 ] && [ -f "$1" ] && printf 'identity=%s\n' "${1#.installed-}"
  exit 0
done
`
