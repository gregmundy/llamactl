package server

import "testing"

func TestParseVersion(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		wantBuild int
		wantSHA   string
		wantErr   bool
	}{
		{
			name:      "standard llama.cpp output",
			input:     "version: 4567 (a1b2c3d4)\nbuilt with Apple clang version 15.0.0\n",
			wantBuild: 4567,
			wantSHA:   "a1b2c3d4",
		},
		{
			name:      "b-prefixed tag form",
			input:     "version: b4567 (a1b2c3d4)\n",
			wantBuild: 4567,
			wantSHA:   "a1b2c3d4",
		},
		{
			name:    "garbage",
			input:   "not a version",
			wantErr: true,
		},
		{
			name:    "empty",
			input:   "",
			wantErr: true,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			v, err := ParseVersion(c.input)
			if c.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %+v", v)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseVersion: %v", err)
			}
			if v.Build != c.wantBuild {
				t.Errorf("Build = %d, want %d", v.Build, c.wantBuild)
			}
			if v.SHA != c.wantSHA {
				t.Errorf("SHA = %q, want %q", v.SHA, c.wantSHA)
			}
		})
	}
}

func TestVersion_AtLeast(t *testing.T) {
	v := Version{Build: 4500}
	if !v.AtLeast(4000) {
		t.Error("4500 >= 4000 should be true")
	}
	if v.AtLeast(5000) {
		t.Error("4500 >= 5000 should be false")
	}
}

// llama.cpp switched from build-number releases (b9222) to semver
// (v1.0.0). `llama-server --version` followed: captured from a llamavm
// build of v1.0.0 on macOS 27.
const semverVersionOutput = "version: 1.0.0-dev (build 1, commit b1b770d)\nbuilt with AppleClang 21.0.0.21000401 for Darwin arm64\n"

func TestParseVersion_SemverRelease(t *testing.T) {
	v, err := ParseVersion(semverVersionOutput)
	if err != nil {
		t.Fatalf("ParseVersion: %v", err)
	}
	if v.Semver != "1.0.0-dev" {
		t.Errorf("Semver = %q, want 1.0.0-dev", v.Semver)
	}
	if v.Build != 1 {
		t.Errorf("Build = %d, want 1", v.Build)
	}
	if v.SHA != "b1b770d" {
		t.Errorf("SHA = %q, want b1b770d", v.SHA)
	}
	if got := v.String(); got != "v1.0.0-dev (b1b770d)" {
		t.Errorf("String() = %q, want v1.0.0-dev (b1b770d)", got)
	}
}

func TestParseVersion_SemverVariants(t *testing.T) {
	for _, tc := range []struct {
		input      string
		semver     string
		build      int
		sha        string
		wantString string
	}{
		{"version: 1.2.3 (build 5123, commit a1b2c3d)\n", "1.2.3", 5123, "a1b2c3d", "v1.2.3 (a1b2c3d)"},
		{"version: v1.10.0 (a1b2c3d)\n", "1.10.0", 0, "a1b2c3d", "v1.10.0 (a1b2c3d)"},
		{"version: 2.0.0-rc1 (commit a1b2c3d)\n", "2.0.0-rc1", 0, "a1b2c3d", "v2.0.0-rc1 (a1b2c3d)"},
	} {
		v, err := ParseVersion(tc.input)
		if err != nil {
			t.Errorf("ParseVersion(%q): %v", tc.input, err)
			continue
		}
		if v.Semver != tc.semver || v.Build != tc.build || v.SHA != tc.sha || v.String() != tc.wantString {
			t.Errorf("ParseVersion(%q) = %+v (%s), want semver %q build %d sha %q (%s)",
				tc.input, v, v.String(), tc.semver, tc.build, tc.sha, tc.wantString)
		}
	}
}

// Every semver release postdates every build-number release, so it
// clears any build floor regardless of its own build counter.
func TestVersion_AtLeast_SemverClearsBuildFloors(t *testing.T) {
	for _, v := range []Version{
		{Semver: "1.0.0-dev", Build: 1},
		{Semver: "1.2.3", Build: 500},
		{Semver: "1.2.3"},
	} {
		if !v.AtLeast(2700) {
			t.Errorf("%+v.AtLeast(2700) = false, want true", v)
		}
	}
}

func TestParseVersion_LegacyBuildHasNoSemver(t *testing.T) {
	v, err := ParseVersion("version: 4567 (a1b2c3d4)\n")
	if err != nil {
		t.Fatal(err)
	}
	if v.Semver != "" || v.String() != "b4567 (a1b2c3d4)" {
		t.Errorf("legacy version = %+v (%s), want no semver and b4567 (a1b2c3d4)", v, v.String())
	}
}
