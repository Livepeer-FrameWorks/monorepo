package cmd

import "strings"

type fleetPlatform struct {
	OS             string `json:"os,omitempty"`
	Distribution   string `json:"distribution,omitempty"`
	Release        string `json:"release,omitempty"`
	Kernel         string `json:"kernel,omitempty"`
	Architecture   string `json:"architecture,omitempty"`
	Virtualization string `json:"virtualization,omitempty"`
	PackageManager string `json:"package_manager,omitempty"`
}

// Print only the platform fields we consume. In particular, never report the
// complete environment or container inspection documents.
const fleetPlatformProbe = `
fw_os=$(uname -s)
fw_manager=
fw_distribution=
fw_release=
fw_virt=
case "$fw_os" in
  Linux)
    if [ -r /etc/os-release ]; then
      fw_distribution=$(sed -n 's/^ID=//p' /etc/os-release | head -n 1 | tr -d '"')
      fw_release=$(sed -n 's/^VERSION_ID=//p' /etc/os-release | head -n 1 | tr -d '"')
    fi
    case "$fw_distribution" in
      arch|archarm|manjaro|endeavouros) command -v pacman >/dev/null 2>&1 && fw_manager=pacman ;;
      *)
        if [ -f /etc/debian_version ] && command -v apt-get >/dev/null 2>&1; then fw_manager=apt; fi
        ;;
    esac
    if command -v systemd-detect-virt >/dev/null 2>&1; then
      fw_virt=$(systemd-detect-virt 2>/dev/null || true)
    fi
    ;;
  Darwin) fw_release=$(sw_vers -productVersion 2>/dev/null || true) ;;
esac
printf 'FW_PLATFORM_OS=%s\nFW_PLATFORM_DISTRIBUTION=%s\nFW_PLATFORM_RELEASE=%s\n' "$fw_os" "$fw_distribution" "$fw_release"
printf 'FW_PLATFORM_KERNEL=%s\nFW_PLATFORM_ARCH=%s\nFW_PLATFORM_VIRTUALIZATION=%s\nFW_PLATFORM_PACKAGE_MANAGER=%s\n' "$(uname -r)" "$(uname -m)" "$fw_virt" "$fw_manager"
`

func parseFleetPlatform(lines []string) fleetPlatform {
	var p fleetPlatform
	for _, line := range lines {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch key {
		case "FW_PLATFORM_OS":
			p.OS = value
		case "FW_PLATFORM_DISTRIBUTION":
			p.Distribution = value
		case "FW_PLATFORM_RELEASE":
			p.Release = value
		case "FW_PLATFORM_KERNEL":
			p.Kernel = value
		case "FW_PLATFORM_ARCH":
			p.Architecture = value
		case "FW_PLATFORM_VIRTUALIZATION":
			p.Virtualization = value
		case "FW_PLATFORM_PACKAGE_MANAGER":
			p.PackageManager = value
		}
	}
	return p
}

func (p fleetPlatform) description() string {
	return strings.Join([]string{dashIfEmpty(p.OS), dashIfEmpty(p.Distribution), dashIfEmpty(p.Release),
		"kernel=" + dashIfEmpty(p.Kernel), "arch=" + dashIfEmpty(p.Architecture),
		"virtualization=" + dashIfEmpty(p.Virtualization), "packages=" + dashIfEmpty(p.PackageManager)}, " ")
}
