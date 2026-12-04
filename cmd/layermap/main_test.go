package main

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseTag(t *testing.T) {
	for _, tt := range []struct {
		tag   string
		ok    bool
		parts version
	}{
		{"v7.4.7", true, version{7, 4, 7, 0}},
		{"v1.0", true, version{1, 0, 0, 0}},
		{"v0.9.1.2", true, version{0, 9, 1, 2}},
		{"v7.4.7-beta", false, version{}},
		{"dev", false, version{}},
	} {
		r, ok := parseTag(tt.tag)
		require.Equal(t, tt.ok, ok, tt.tag)
		require.Equal(t, tt.parts, r.Parts, tt.tag)
	}
}

func TestParseLayer(t *testing.T) {
	require.Equal(t, 234, parseLayer("a#1 = A;\n\n// LAYER 234\n"))
	// Old schemas end the line with a space.
	require.Equal(t, 132, parseLayer("// LAYER 132 \n"))
	require.Zero(t, parseLayer("// no layer\n"))
}

func TestPrerelease(t *testing.T) {
	const release = "constexpr auto AppBetaVersion = false;\nconstexpr auto AppAlphaVersion = TDESKTOP_ALPHA_VERSION;\n"
	require.False(t, prerelease(release))
	require.True(t, prerelease(strings.Replace(release, "false", "true", 1)))
	require.True(t, prerelease("constexpr auto AppAlphaVersion = 1004001001ULL;\n"))
}

func TestGenerate(t *testing.T) {
	var releases []release
	for _, v := range []struct {
		tag   string
		layer int
	}{{"v7.4.7", 234}, {"v7.4.6", 234}, {"v7.4.10", 234}, {"v7.4.0", 233}} {
		r, ok := parseTag(v.tag)
		require.True(t, ok)
		r.Layer = v.layer
		releases = append(releases, r)
	}
	src, err := generate("device", "v7.4.10", releases)
	require.NoError(t, err)
	_, err = parser.ParseFile(token.NewFileSet(), "", src, 0)
	require.NoError(t, err)
	require.Contains(t, string(src), `233: {"7.4.0"},`)
	// Versions compare by number, not as text.
	require.Contains(t, string(src), `234: {"7.4.6", "7.4.7", "7.4.10"},`)
}

func testDesktop(t *testing.T) desktop {
	t.Helper()
	var d desktop
	for _, v := range []struct {
		tag   string
		layer int
		pre   bool
	}{
		{"v7.4.0", 233, false}, {"v7.4.4", 233, false}, {"v7.4.5", 233, true},
		{"v7.4.6", 234, false}, {"v7.4.7", 234, false},
		{"v7.5.0", 236, false},
	} {
		r, ok := parseTag(v.tag)
		require.True(t, ok)
		r.Layer, r.Pre = v.layer, v.pre
		d = append(d, r)
	}
	return d
}

func TestReadClient(t *testing.T) {
	d := testDesktop(t)
	write := func(t *testing.T, files map[string]string) string {
		t.Helper()
		dir := t.TempDir()
		for name, data := range files {
			p := filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o700))
			require.NoError(t, os.WriteFile(p, []byte(data), 0o600))
		}
		return dir
	}
	const registry = "package tg\n\nconst Layer = 234\n"

	// The version DeviceTDesktopWindows sends, even if not a stable release.
	c, err := readClient(write(t, map[string]string{
		"tg/tl_registry_gen.go":            registry,
		"telegram/tdesktop_version_gen.go": "package telegram\n\nconst tdesktopAppVersion = \"7.4.8\"\n",
	}), d)
	require.NoError(t, err)
	require.Equal(t, client{Layer: 234, Version: version{7, 4, 8}, From: "DeviceTDesktopWindows"}, c)

	// Releases before it: the newest stable Desktop of the layer.
	c, err = readClient(write(t, map[string]string{"tg/tl_registry_gen.go": registry}), d)
	require.NoError(t, err)
	require.Equal(t, version{7, 4, 7}, c.Version)

	// A layer no Desktop had reports nothing.
	c, err = readClient(write(t, map[string]string{"tg/tl_registry_gen.go": "const Layer = 235\n"}), d)
	require.NoError(t, err)
	require.False(t, covers(c, version{7, 0, 0}))
}

func TestCovers(t *testing.T) {
	c := client{Layer: 234, Version: version{7, 4, 7}}
	require.True(t, covers(c, version{7, 4, 6}))
	require.True(t, covers(c, version{7, 4, 7}))
	require.False(t, covers(c, version{7, 5, 0}))
	require.False(t, covers(client{Layer: 235}, version{7, 0, 0}))
}

func TestPick(t *testing.T) {
	clients := map[string]client{
		"v0.166.0": {Layer: 233, Version: version{7, 4, 4}},
		"v0.167.0": {Layer: 234, Version: version{7, 4, 7}},
		"v0.167.3": {Layer: 234, Version: version{7, 4, 7}},
		"v0.168.0": {Layer: 236, Version: version{7, 5, 0}},
		"v0.169.0": {Layer: 236, Version: version{7, 5, 1}},
	}
	var asked []string
	read := func(v string) (client, error) {
		asked = append(asked, v)
		return clients[v], nil
	}
	all := []string{"v0.166.0", "v0.167.0", "v0.167.3", "v0.168.0", "v0.169.0"}

	// The oldest release that covers the sessions.
	v, c, ok, err := pick(all, "v0.166.0", version{7, 4, 7}, read)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "v0.167.0", v)
	require.Equal(t, version{7, 4, 7}, c.Version)

	v, _, ok, err = pick(all, "v0.167.3", version{7, 5, 0}, read)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "v0.168.0", v)

	// Nothing covers a newer Desktop yet: only the latest is downloaded.
	asked = nil
	_, _, ok, err = pick(all[:3], "v0.166.0", version{7, 5, 0}, read)
	require.NoError(t, err)
	require.False(t, ok)
	require.Equal(t, []string{"v0.167.3"}, asked)

	// Already on the latest.
	_, _, ok, err = pick(all, "v0.169.0", version{7, 6, 0}, read)
	require.NoError(t, err)
	require.False(t, ok)
}
