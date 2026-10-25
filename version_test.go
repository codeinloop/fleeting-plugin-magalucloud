package magalucloud

import (
	"testing"

	"gitlab.com/gitlab-org/fleeting/fleeting/plugin"
)

// Without -ldflags -X (as under `go test`) the documented defaults apply.
func TestVersionDefaults(t *testing.T) {
	want := plugin.VersionInfo{
		Name:      "fleeting-plugin-magalucloud",
		Version:   "dev",
		Revision:  "HEAD",
		Reference: "HEAD",
		BuiltAt:   "now",
	}
	if Version != want {
		t.Fatalf("Version = %+v, want %+v", Version, want)
	}
}

// Each linker-injectable variable must feed the matching VersionInfo field.
func TestVersionInfoWiring(t *testing.T) {
	oldName, oldVersion, oldRevision, oldReference, oldBuilt := NAME, VERSION, REVISION, REFERENCE, BUILT
	t.Cleanup(func() {
		NAME, VERSION, REVISION, REFERENCE, BUILT = oldName, oldVersion, oldRevision, oldReference, oldBuilt
	})

	tests := []struct {
		name string
		got  func(plugin.VersionInfo) string
		want string
	}{
		{"name", func(v plugin.VersionInfo) string { return v.Name }, "n"},
		{"version", func(v plugin.VersionInfo) string { return v.Version }, "v"},
		{"revision", func(v plugin.VersionInfo) string { return v.Revision }, "r"},
		{"reference", func(v plugin.VersionInfo) string { return v.Reference }, "f"},
		{"built at", func(v plugin.VersionInfo) string { return v.BuiltAt }, "b"},
	}

	NAME, VERSION, REVISION, REFERENCE, BUILT = "n", "v", "r", "f", "b"
	info := newVersionInfo()
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.got(info); got != tt.want {
				t.Fatalf("got %q, want %q", got, tt.want)
			}
		})
	}
}
