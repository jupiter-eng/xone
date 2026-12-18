package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// legacyConf is a file written in another service's format: lower-case keys, several top-level
// blocks, read whole through one key
type legacyConf struct {
	Server struct {
		Port    int           `yaml:"port"`
		Timeout time.Duration `yaml:"timeout"`
	} `yaml:"server"`
	Sync struct {
		Batch int    `yaml:"batch"`
		Token string `yaml:"token"`
	} `yaml:"sync"`
}

func defaultLegacy() *legacyConf {
	c := &legacyConf{}
	c.Server.Port, c.Server.Timeout, c.Sync.Batch = 1, time.Second, 10
	return c
}

// loadOnly loads base and returns the error, for the cases that fail while the files are read
func loadOnly(t *testing.T, base string) error {
	t.Helper()
	Reset()
	t.Cleanup(Reset)
	return Load(base)
}

func TestLoad_IncludePlacesWholeFileUnderKey(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "conf/application.yml", map[string]string{
		"conf/application.yml": "XApp:\n  Include:\n    Legacy: ../config/app.yaml\nDemo:\n  Addr: base:1\n",
		"config/app.yaml":      "server:\n  port: 8080\nsync:\n  batch: 500\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if c.Server.Port != 8080 || c.Sync.Batch != 500 {
		t.Errorf("one Unmarshal must decode every block of the included file, got=%+v", c)
	}
	if c.Server.Timeout != time.Second {
		t.Errorf("a field the included file does not set must keep its default, Timeout=%v", c.Server.Timeout)
	}
	if got := Unclaimed(); len(got) != 1 || got[0] != "Demo" {
		t.Errorf("the included file must take one top-level key alone, unclaimed=%v", got)
	}
}

func TestLoad_IncludeOverridesIncluderAndProfileOverridesInclude(t *testing.T) {
	// base < base's include < the profile file < the profile's include: the same order as Import
	withProfileEnv(t, "prod")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n" +
			"Legacy:\n  server:\n    port: 1\n    timeout: 5s\n",
		"app.yaml":             "server:\n  port: 2\nsync:\n  batch: 2\n",
		"application-prod.yml": "XApp:\n  Include: {Legacy: app-prod-override.yaml}\nLegacy:\n  sync:\n    batch: 3\n",
		// This file is the profile's include, so it overrides the profile file itself
		"app-prod-override.yaml": "sync:\n  token: prod\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if c.Server.Port != 2 {
		t.Errorf("an included file must override the file including it, port=%d", c.Server.Port)
	}
	if c.Server.Timeout != 5*time.Second {
		t.Errorf("maps merge: what the includer writes and the included file does not must stay, timeout=%v", c.Server.Timeout)
	}
	if c.Sync.Batch != 3 {
		t.Errorf("a profile file must override the base file's include, batch=%d", c.Sync.Batch)
	}
	if c.Sync.Token != "prod" {
		t.Errorf("the profile file's own include must take effect, token=%q", c.Sync.Token)
	}
}

func TestLoad_IncludeComesAfterImports(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		// Include is written first on purpose: the order is the loader's, not the order of the keys
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n  Import: shared.yml\n",
		"shared.yml":      "Legacy:\n  server:\n    port: 1\n",
		"app.yaml":        "server:\n  port: 2\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if c.Server.Port != 2 {
		t.Errorf("an included file must override the files imported alongside it, port=%d", c.Server.Port)
	}
}

func TestLoad_IncludeInImportedFileResolvesAgainstThatFile(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml":     "XApp:\n  Import: parts/legacy.yml\n",
		"parts/legacy.yml":    "XApp:\n  Include: {Legacy: data/app.yaml}\n",
		"parts/data/app.yaml": "server:\n  port: 7\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if c.Server.Port != 7 {
		t.Errorf("a relative Include path must resolve against the file that wrote it, port=%d", c.Server.Port)
	}
}

func TestLoad_IncludeSeveralFilesInOrder(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include:\n    Legacy: app.yaml\n    Other: other.yaml\n",
		"app.yaml":        "server:\n  port: 1\n",
		"other.yaml":      "server:\n  port: 2\n",
	})

	a, b := defaultLegacy(), defaultLegacy()
	if err := LoadInto(base, "Legacy", a); err != nil {
		t.Fatal(err)
	}
	if err := Unmarshal("Other", b); err != nil {
		t.Fatal(err)
	}
	if a.Server.Port != 1 || b.Server.Port != 2 {
		t.Errorf("each file must go under its own key, Legacy=%d Other=%d", a.Server.Port, b.Server.Port)
	}
}

func TestLoad_OptionalIncludeMayBeMissing(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: optional:missing.yaml}\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatalf("an optional: file that does not exist must not be an error: %v", err)
	}
	if c.Server.Port != 1 {
		t.Errorf("with the file missing the defaults must stay, port=%d", c.Server.Port)
	}
	if Has("Legacy") {
		t.Error("a missing optional file must leave its key unconfigured")
	}
}

func TestLoad_IncludeMissingFileIsError(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: missing.yaml}\n",
	})
	err := loadOnly(t, base)
	if err == nil || !strings.Contains(err.Error(), "missing.yaml") {
		t.Fatalf("a required file that is not there must fail naming it, got=%v", err)
	}
}

func TestLoad_IncludedEmptyFileLeavesKeyUnconfigured(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n",
		"app.yaml":        "# nothing configured yet\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if Has("Legacy") || c.Server.Port != 1 {
		t.Errorf("an empty included file must contribute nothing, Has=%v port=%d", Has("Legacy"), c.Server.Port)
	}
}

func TestLoad_IncludedFilePlaceholdersAreExpanded(t *testing.T) {
	withProfileEnv(t, "")
	t.Setenv("LEGACY_TOKEN", "tok")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n",
		"app.yaml":        "sync:\n  token: ${LEGACY_TOKEN}\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if c.Sync.Token != "tok" {
		t.Errorf("a placeholder inside an included file must expand, token=%q", c.Sync.Token)
	}

	os.Unsetenv("LEGACY_TOKEN")
	err := loadOnly(t, base)
	if err == nil || !strings.Contains(err.Error(), "LEGACY_TOKEN") {
		t.Errorf("an unset required placeholder in an included file must fail startup, got=%v", err)
	}
}

func TestLoad_IncludePathPlaceholdersAreExpanded(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "conf/application.yml", map[string]string{
		"conf/application.yml": "XApp:\n  Include: {Legacy: \"${LEGACY_DIR}/app.yaml\"}\n",
		"legacy/app.yaml":      "server:\n  port: 9\n",
	})
	t.Setenv("LEGACY_DIR", filepath.Join(filepath.Dir(filepath.Dir(base)), "legacy"))

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	if c.Server.Port != 9 {
		t.Errorf("a placeholder in an Include path must expand before the file is read, port=%d", c.Server.Port)
	}

	os.Unsetenv("LEGACY_DIR")
	err := loadOnly(t, base)
	if err == nil || !strings.Contains(err.Error(), "XApp.Include") || !strings.Contains(err.Error(), "LEGACY_DIR") {
		t.Errorf("an unset placeholder in an Include path must fail naming XApp.Include, got=%v", err)
	}
}

func TestLoad_IncludedFileErrorNamesItsFileAndLine(t *testing.T) {
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n",
		"app.yaml":        "server:\n  port: 1\n  prot: 2\n",
	})

	err := LoadInto(base, "Legacy", defaultLegacy())
	if err == nil || !strings.Contains(err.Error(), "app.yaml:3") || !strings.Contains(err.Error(), "prot") {
		t.Errorf("a misspelled field must be reported at the included file's own line, got=%v", err)
	}
}

func TestLoad_IncludedFileIsDataOnly(t *testing.T) {
	// The XApp of an included file is that key's data: its Import is not followed and its Profiles
	// is not taken as the active profiles
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n",
		"app.yaml":        "XApp:\n  Import: missing.yml\n  Profiles: prod\nserver:\n  port: 3\n",
	})

	var c struct {
		XApp struct {
			Import   string `yaml:"Import"`
			Profiles string `yaml:"Profiles"`
		} `yaml:"XApp"`
		Server struct {
			Port int `yaml:"port"`
		} `yaml:"server"`
	}
	if err := LoadInto(base, "Legacy", &c); err != nil {
		t.Fatalf("an included file's XApp must not be followed: %v", err)
	}
	if c.XApp.Import != "missing.yml" || c.XApp.Profiles != "prod" || c.Server.Port != 3 {
		t.Errorf("the included file must arrive whole and as written, got=%+v", c)
	}
}

func TestLoad_IncludeTakenOutOfXApp(t *testing.T) {
	// xapp decodes XApp strictly: an Include still there would be a field it does not recognize, and
	// an XApp left with Include alone would be a block nobody claims
	withProfileEnv(t, "")
	base := files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Name: demo\n  Include: {Legacy: app.yaml}\n",
		"app.yaml":        "server:\n  port: 3\n",
	})
	var app struct {
		Name string `yaml:"Name"`
	}
	if err := LoadInto(base, AppKey, &app); err != nil || app.Name != "demo" {
		t.Errorf("XApp must be left with Name alone, got=%+v err=%v", app, err)
	}

	base = files(t, "application.yml", map[string]string{
		"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n",
		"app.yaml":        "server:\n  port: 3\n",
	})
	if err := loadOnly(t, base); err != nil {
		t.Fatal(err)
	}
	if Has(AppKey) {
		t.Error("an XApp holding Include alone must be taken away with it")
	}
}

func TestLoad_SameFileIncludedUnderSameKeyTwiceCountsOnce(t *testing.T) {
	withProfileEnv(t, "prod")
	base := files(t, "application.yml", map[string]string{
		"application.yml":      "XApp:\n  Include: {Legacy: app.yaml}\n",
		"application-prod.yml": "XApp:\n  Include: {Legacy: app.yaml}\nLegacy:\n  server:\n    port: 5\n",
		"app.yaml":             "server:\n  port: 1\n",
	})

	c := defaultLegacy()
	if err := LoadInto(base, "Legacy", c); err != nil {
		t.Fatal(err)
	}
	// Read once, where base included it: the profile file's own value still wins over it
	if c.Server.Port != 5 {
		t.Errorf("a file included again under the same key must count once, as an import does, port=%d", c.Server.Port)
	}
}

func TestLoad_IncludeRejects(t *testing.T) {
	cases := map[string]struct {
		files map[string]string
		want  []string
	}{
		"written as a list": {
			files: map[string]string{"application.yml": "XApp:\n  Include: [app.yaml]\n"},
			want:  []string{"XApp.Include", "must map a top-level key to a path"},
		},
		"written as a string": {
			files: map[string]string{"application.yml": "XApp:\n  Include: app.yaml\n"},
			want:  []string{"XApp.Include", "must map a top-level key to a path"},
		},
		"a path that is a list": {
			files: map[string]string{"application.yml": "XApp:\n  Include: {Legacy: [app.yaml]}\n"},
			want:  []string{"XApp.Include.Legacy", "must be a path"},
		},
		"an empty path": {
			files: map[string]string{"application.yml": "XApp:\n  Include: {Legacy: \"\"}\n"},
			want:  []string{"XApp.Include.Legacy", "must be a path"},
		},
		"a null path": {
			files: map[string]string{"application.yml": "XApp:\n  Include: {Legacy: ~}\n"},
			want:  []string{"XApp.Include.Legacy", "must be a path"},
		},
		"an empty key": {
			files: map[string]string{"application.yml": "XApp:\n  Include: {\"\": app.yaml}\n", "app.yaml": "Demo:\n  Addr: a:1\n"},
			want:  []string{"every key must name a top-level block"},
		},
		"included under XApp": {
			files: map[string]string{"application.yml": "XApp:\n  Include: {XApp: app.yaml}\n", "app.yaml": "Name: x\n"},
			want:  []string{"cannot include a file under XApp"},
		},
		"one file under two keys": {
			files: map[string]string{
				"application.yml": "XApp:\n  Include: {Legacy: app.yaml, Other: app.yaml}\n",
				"app.yaml":        "server:\n  port: 1\n",
			},
			want: []string{"app.yaml is included under both Legacy and Other"},
		},
		"imported, then included": {
			files: map[string]string{
				"application.yml": "XApp:\n  Import: app.yaml\n  Include: {Legacy: app.yaml}\n",
				"app.yaml":        "Demo:\n  Addr: a:1\n",
			},
			want: []string{"app.yaml is both read as configuration and included under Legacy"},
		},
		"included, then imported": {
			files: map[string]string{
				"application.yml": "XApp:\n  Include: {Legacy: app.yaml}\n  Import: shared.yml\n",
				"shared.yml":      "XApp:\n  Import: app.yaml\n",
				"app.yaml":        "server:\n  port: 1\n",
			},
			// shared.yml's import is read while base's imports are, before base's includes
			want: []string{"app.yaml is both read as configuration and included under Legacy"},
		},
		"the base file included": {
			files: map[string]string{"application.yml": "XApp:\n  Include: {Legacy: application.yml}\n"},
			want:  []string{"application.yml is both read as configuration and included under Legacy"},
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			withProfileEnv(t, "")
			err := loadOnly(t, files(t, "application.yml", tc.files))
			if err == nil {
				t.Fatal("the configuration must be refused")
			}
			for _, w := range tc.want {
				if !strings.Contains(err.Error(), w) {
					t.Errorf("the error must hold %q, got=%v", w, err)
				}
			}
		})
	}
}

func TestEnsure_XONE_DEBUGListsIncludedFileUnderItsKey(t *testing.T) {
	t.Setenv(DebugEnvKey, "1")
	withProfileEnv(t, "")
	dir := t.TempDir()
	out := debugLoad(t, dir, map[string]string{
		"conf/application.yml": "XApp:\n  Include: {Legacy: ../config/app.yaml}\n",
		"config/app.yaml":      "server:\n  port: 8080\nadmin:\n  password: plain-s3cret\n",
	}, "conf/application.yml")

	for _, want := range []string{
		"1. " + filepath.Join(dir, "conf/application.yml") + "\n",
		"2. " + filepath.Join(dir, "config/app.yaml") + " (under Legacy)\n",
		"Legacy:\n",
		"port: 8080",
		"password: '***'",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("the debug output must hold %q, got=\n%s", want, out)
		}
	}
	if strings.Contains(out, "plain-s3cret") {
		t.Errorf("a credential inside an included file must be masked, got=\n%s", out)
	}
}
