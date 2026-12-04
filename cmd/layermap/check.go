package main

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-faster/errors"
	"golang.org/x/mod/semver"

	"github.com/gotd/td/session/tdesktop"
)

const gotdModule = "github.com/gotd/td"

// Exit codes of check beyond 0 (fine) and 1 (failed).
const (
	exitUpdate = 3 // a newer gotd release covers the sessions
	exitWait   = 4 // no gotd release covers them yet
)

var gotdLayerRe = regexp.MustCompile(`(?m)^const Layer = (\d+)$`)

// gotdLayer reads tg.Layer from a gotd source tree.
func gotdLayer(dir string) (int, error) {
	b, err := os.ReadFile(filepath.Join(dir, "tg", "tl_registry_gen.go"))
	if err != nil {
		return 0, errors.Wrap(err, "read tg.Layer")
	}
	m := gotdLayerRe.FindSubmatch(b)
	if m == nil {
		return 0, errors.New("no tg.Layer in tg/tl_registry_gen.go")
	}
	return strconv.Atoi(string(m[1]))
}

// goJSON runs the go command in dir and decodes its JSON output into v.
func goJSON(dir string, v any, args ...string) error {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return errors.Wrapf(err, "go %s: %s", strings.Join(args, " "), strings.TrimSpace(stderr.String()))
	}
	return json.Unmarshal(out, v)
}

// modules looks gotd up through the go command.
type modules struct {
	// mod is the directory of the module that uses gotd.
	mod string
	// tmp is a directory outside any module, for queries of other versions.
	tmp string
}

// current returns the version and the source of gotd used by the module.
func (m modules) current() (ver, dir string, _ error) {
	var mod struct {
		Version string
		Dir     string
		Replace *struct {
			Version string
			Dir     string
		}
	}
	if err := goJSON(m.mod, &mod, "list", "-m", "-json", gotdModule); err != nil {
		if strings.Contains(err.Error(), "not a known dependency") {
			return "", "", errors.Errorf("the module in %s does not use %s: point -mod at the one that does", m.mod, gotdModule)
		}
		return "", "", err
	}
	ver, dir = mod.Version, mod.Dir
	if mod.Replace != nil {
		ver, dir = mod.Replace.Version, mod.Replace.Dir
	}
	if dir == "" {
		return "", "", errors.Errorf("%s is not downloaded: run go mod download", gotdModule)
	}
	return ver, dir, nil
}

// versions returns the released versions of gotd, oldest first.
func (m modules) versions() ([]string, error) {
	var mod struct{ Versions []string }
	if err := goJSON(m.tmp, &mod, "list", "-m", "-versions", "-json", gotdModule+"@latest"); err != nil {
		return nil, err
	}
	var out []string
	for _, v := range mod.Versions {
		if semver.Prerelease(v) == "" {
			out = append(out, v)
		}
	}
	semver.Sort(out)
	return out, nil
}

// layer downloads a gotd release and returns its tg.Layer.
func (m modules) layer(ver string) (int, error) {
	var mod struct{ Dir string }
	if err := goJSON(m.tmp, &mod, "mod", "download", "-json", gotdModule+"@"+ver); err != nil {
		return 0, err
	}
	return gotdLayer(mod.Dir)
}

// covers reports the Desktop release a client on a layer reports and
// whether it is not older than need: a session that ran on need may go on
// with a newer version, as after an update of Desktop, but not an older one.
func covers(d desktop, layer int, need version) (release, bool) {
	r, ok := d.newest(layer)
	return r, ok && r.Parts.compare(need) >= 0
}

// pick returns the oldest of the gotd versions after current whose layer
// covers need, false if none does. It asks for the layer of the latest
// first, so that waiting costs one download.
func pick(d desktop, versions []string, current string, need version, layer func(string) (int, error)) (string, release, bool, error) {
	var newer []string
	for _, v := range versions {
		if current == "" || semver.Compare(v, current) > 0 {
			newer = append(newer, v)
		}
	}
	if len(newer) == 0 {
		return "", release{}, false, nil
	}
	l, err := layer(newer[len(newer)-1])
	if err != nil {
		return "", release{}, false, err
	}
	if _, ok := covers(d, l, need); !ok {
		return "", release{}, false, nil
	}
	for _, v := range newer {
		l, err := layer(v)
		if err != nil {
			return "", release{}, false, err
		}
		if r, ok := covers(d, l, need); ok {
			return v, r, true, nil
		}
	}
	return "", release{}, false, nil
}

// session is a tdata root and the Desktop version that ran it.
type session struct {
	Path    string
	Version version
}

func fromAppVersion(v tdesktop.AppVersion) version {
	return version{v.Major(), v.Minor(), v.Patch()}
}

func (v version) String() string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

func runCheck(args []string, w io.Writer) (int, error) {
	set := flag.NewFlagSet("check", flag.ExitOnError)
	set.Usage = func() {
		fmt.Fprintln(set.Output(), "Usage: layermap check -tdesktop DIR [-mod DIR] TDATA...")
		fmt.Fprintln(set.Output(), "\nChecks that the gotd of a module may run Telegram Desktop sessions: the")
		fmt.Fprintln(set.Output(), "Desktop version of its layer must not be older than the one that ran them.")
		fmt.Fprintf(set.Output(), "Exits with %d if a newer gotd release is needed, %d if none is out yet.\n\n", exitUpdate, exitWait)
		set.PrintDefaults()
	}
	var (
		dir = set.String("tdesktop", "", "tdesktop git checkout with its tags (required)")
		mod = set.String("mod", ".", "module that uses gotd")
	)
	_ = set.Parse(args)
	if *dir == "" || set.NArg() == 0 {
		set.Usage()
		return 2, nil
	}

	var sessions []session
	for _, p := range set.Args() {
		v, err := tdesktop.ReadAppVersion(os.DirFS(p))
		if err != nil {
			return 1, errors.Errorf("%s is not a Telegram Desktop tdata directory: %v", p, err)
		}
		sessions = append(sessions, session{Path: p, Version: fromAppVersion(v)})
	}

	releases, err := repo(*dir).releases()
	if err != nil {
		return 1, err
	}
	d := desktop(releases)

	tmp, err := os.MkdirTemp("", "layermap")
	if err != nil {
		return 1, errors.Wrap(err, "temp dir")
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	m := modules{mod: *mod, tmp: tmp}
	cur, curDir, err := m.current()
	if err != nil {
		return 1, err
	}
	curLayer, err := gotdLayer(curDir)
	if err != nil {
		return 1, err
	}
	reported, ok := d.newest(curLayer)
	if !ok {
		return 1, errors.Errorf("gotd %s is on layer %d, which no stable Telegram Desktop has: it can't report a Desktop version", cur, curLayer)
	}
	fmt.Fprintf(w, "gotd %s: layer %d, reports Telegram Desktop %s\n", cur, curLayer, reported.Version)

	var (
		need  version
		ahead []session
	)
	for _, s := range sessions {
		layer := "?"
		if r, ok := d.find(s.Version); ok {
			layer = strconv.Itoa(r.Layer)
		} else if s.Version.compare(d[len(d)-1].Parts) > 0 {
			return 1, errors.Errorf(`%s was last run by Telegram Desktop %s,
but the tdesktop checkout %s knows releases up to %s only.
Fetch the new releases and run again:

	git -C %s fetch --tags`, s.Path, s.Version, *dir, d[len(d)-1].Version, *dir)
		}
		state := "ok"
		if s.Version.compare(reported.Parts) > 0 {
			state = "newer than " + reported.Version
			ahead = append(ahead, s)
		}
		fmt.Fprintf(w, "%s: Telegram Desktop %s (layer %s): %s\n", s.Path, s.Version, layer, state)
		if s.Version.compare(need) > 0 {
			need = s.Version
		}
	}
	if len(ahead) == 0 {
		return 0, nil
	}

	versions, err := m.versions()
	if err != nil {
		return 1, err
	}
	v, r, ok, err := pick(d, versions, cur, need, m.layer)
	if err != nil {
		return 1, err
	}
	if ok {
		fmt.Fprintf(w, "\nUpdate gotd: it will report Telegram Desktop %s (layer %d)\n\n\tgo get %s@%s\n", r.Version, r.Layer, gotdModule, v)
		return exitUpdate, nil
	}
	fmt.Fprintf(w, "\nWait for a gotd release on a newer layer: none reports Telegram Desktop %s or newer yet.\n", need)
	fmt.Fprintf(w, "Until then don't run these sessions, it would downgrade them:\n")
	for _, s := range ahead {
		fmt.Fprintf(w, "\t%s (%s)\n", s.Path, s.Version)
	}
	return exitWait, nil
}
