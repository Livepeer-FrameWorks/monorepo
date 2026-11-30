package edgeseed

import (
	"maps"
	"slices"
	"strings"
	"testing"

	"frameworks/api_sidecar/internal/updater"
)

func TestComponentsToInstall(t *testing.T) {
	versions := func(values map[string]string) map[string]string {
		t.Helper()
		env := map[string]string{}
		for name, version := range values {
			key, err := updater.ComponentVersionKey(name)
			if err != nil {
				t.Fatal(err)
			}
			env[key] = version
		}
		return env
	}
	all := func(version string) map[string]string {
		return map[string]string{"helmsman": version, "mist": version, "caddy": version}
	}
	with := func(base map[string]string, name, version string) map[string]string {
		out := maps.Clone(base)
		out[name] = version
		return out
	}

	for name, tc := range map[string]struct {
		installed, seeded map[string]string
		missing           []string
		want              string
	}{
		"first boot":    {missing: []string{"helmsman", "mist", "caddy"}, want: "caddy helmsman mist"},
		"same image":    {installed: all("new"), seeded: all("new"), want: ""},
		"newer image":   {installed: all("old"), seeded: all("old"), want: "caddy helmsman mist"},
		"all by update": {installed: all("pushed"), seeded: all("old"), want: ""},
		"only Mist by update": {
			installed: with(all("old"), "mist", "pushed"), seeded: all("old"), want: "caddy helmsman",
		},
		"only Helmsman by update keeps Mist": {
			installed: with(all("old"), "helmsman", "pushed"), seeded: all("old"), want: "caddy",
		},
		"Helmsman updated to the image's version": {
			installed: with(all("old"), "helmsman", "new"), seeded: all("old"), want: "caddy mist",
		},
		"missing Mist comes with its Helmsman": {
			installed: with(all("old"), "helmsman", "pushed"), seeded: all("old"), missing: []string{"mist"},
			want: "caddy helmsman mist",
		},
		"Mist without a version comes with its Helmsman": {
			installed: map[string]string{"helmsman": "pushed", "mist": "", "caddy": "new"}, seeded: all("new"),
			want: "helmsman mist",
		},
		"missing Mist beside the image's Helmsman": {
			installed: all("new"), seeded: all("new"), missing: []string{"mist"}, want: "mist",
		},
		"missing Helmsman lets Mist follow": {
			installed: with(all("old"), "helmsman", "pushed"), seeded: all("old"), missing: []string{"helmsman"},
			want: "caddy helmsman mist",
		},
	} {
		t.Run(name, func(t *testing.T) {
			install, err := componentsToInstall(
				func(comp component) bool { return slices.Contains(tc.missing, comp.name) },
				versions(tc.installed), versions(tc.seeded), versions(all("new")))
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(slices.Sorted(maps.Keys(install)), " "); got != tc.want {
				t.Errorf("installs %q, want %q", got, tc.want)
			}
		})
	}

	baked := all("new")
	delete(baked, "mist")
	if _, err := componentsToInstall(func(component) bool { return true }, nil, nil, versions(baked)); err == nil {
		t.Error("an image without a Mist version was accepted")
	}
}
