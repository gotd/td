package main

import (
	"bytes"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/go-faster/errors"
)

// schemaPaths are where tdesktop kept its API schema, newest first.
var schemaPaths = []string{
	"Telegram/SourceFiles/mtproto/scheme/api.tl",
	"Telegram/Resources/tl/api.tl",
	"Telegram/SourceFiles/mtproto/scheme.tl",
	"Telegram/Resources/scheme.tl",
}

const versionPath = "Telegram/SourceFiles/core/version.h"

var (
	tagRe   = regexp.MustCompile(`^v(\d+)\.(\d+)(?:\.(\d+))?(?:\.(\d+))?$`)
	layerRe = regexp.MustCompile(`(?m)^//\s*LAYER\s+(\d+)\s*$`)
	betaRe  = regexp.MustCompile(`(?m)^constexpr auto AppBetaVersion = true;`)
	alphaRe = regexp.MustCompile(`(?m)^constexpr auto AppAlphaVersion = (\d+)ULL;`)
)

// version is a Telegram Desktop version, compared by its numbers.
type version [4]int

func (v version) compare(o version) int { return slices.Compare(v[:], o[:]) }

// release is a tagged version of Telegram Desktop.
type release struct {
	Version string
	Parts   version
	Layer   int
	// Pre is set for beta and alpha builds.
	Pre bool
}

func compareReleases(a, b release) int { return a.Parts.compare(b.Parts) }

// parseTag returns the version of a release tag such as v7.4.7.
func parseTag(tag string) (release, bool) {
	m := tagRe.FindStringSubmatch(tag)
	if m == nil {
		return release{}, false
	}
	r := release{Version: strings.TrimPrefix(tag, "v")}
	for i := range r.Parts {
		if m[i+1] != "" {
			r.Parts[i], _ = strconv.Atoi(m[i+1])
		}
	}
	return r, true
}

// parseLayer returns the layer of an api.tl, zero if it has none.
func parseLayer(schema string) int {
	m := layerRe.FindStringSubmatch(schema)
	if m == nil {
		return 0
	}
	layer, _ := strconv.Atoi(m[1])
	return layer
}

// prerelease reports whether a version.h is of a beta or alpha build.
func prerelease(versionH string) bool {
	if betaRe.MatchString(versionH) {
		return true
	}
	m := alphaRe.FindStringSubmatch(versionH)
	return m != nil && m[1] != "0"
}

type repo string

func (r repo) git(args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-C", string(r)}, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return "", errors.Wrapf(err, "git %s: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
	}
	return string(out), nil
}

// show returns a file at a tag, false if it isn't there.
func (r repo) show(tag, path string) (string, bool) {
	s, err := r.git("show", tag+":"+path)
	return s, err == nil
}

// release reads a tag, false if it is no release with a schema.
func (r repo) release(tag string) (release, bool) {
	rel, ok := parseTag(tag)
	if !ok {
		return release{}, false
	}
	for _, p := range schemaPaths {
		if s, ok := r.show(tag, p); ok {
			rel.Layer = parseLayer(s)
			break
		}
	}
	if rel.Layer == 0 {
		return release{}, false
	}
	if v, ok := r.show(tag, versionPath); ok {
		rel.Pre = prerelease(v)
	}
	return rel, true
}

// releases reads the releases of a tdesktop checkout, oldest first.
func (r repo) releases() ([]release, error) {
	tags, err := r.git("tag", "-l", "v*")
	if err != nil {
		return nil, err
	}
	var out []release
	for _, tag := range strings.Fields(tags) {
		if rel, ok := r.release(tag); ok {
			out = append(out, rel)
		}
	}
	if len(out) == 0 {
		return nil, errors.Errorf("no releases found in %s", string(r))
	}
	slices.SortFunc(out, compareReleases)
	return out, nil
}

// desktop is what the releases of Telegram Desktop say about layers.
type desktop []release

// newest returns the newest stable release on a layer, false if none.
func (d desktop) newest(layer int) (release, bool) {
	for i := len(d) - 1; i >= 0; i-- {
		if r := d[i]; r.Layer == layer && !r.Pre {
			return r, true
		}
	}
	return release{}, false
}

// find returns the release of a version, false if the tags lack it.
func (d desktop) find(v version) (release, bool) {
	for _, r := range d {
		if r.Parts == v {
			return r, true
		}
	}
	return release{}, false
}
