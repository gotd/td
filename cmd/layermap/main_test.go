package main

import (
	"go/parser"
	"go/token"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseTag(t *testing.T) {
	for _, tt := range []struct {
		tag   string
		ok    bool
		parts [4]int
	}{
		{"v7.4.7", true, [4]int{7, 4, 7, 0}},
		{"v1.0", true, [4]int{1, 0, 0, 0}},
		{"v0.9.1.2", true, [4]int{0, 9, 1, 2}},
		{"v7.4.7-beta", false, [4]int{}},
		{"dev", false, [4]int{}},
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
