package tdesktop

import (
	"encoding/binary"
	"fmt"
	"io"
	"io/fs"
	"path"
	"strconv"
	"strings"

	"github.com/go-faster/errors"
	"go.uber.org/multierr"
)

// AppVersion is a Telegram Desktop version as its storage files keep it in
// their header: 7004007 is 7.4.7.
type AppVersion uint32

// Major returns the major version, 7 of 7.4.7.
func (v AppVersion) Major() int { return int(v / 1000000) }

// Minor returns the minor version, 4 of 7.4.7.
func (v AppVersion) Minor() int { return int(v / 1000 % 1000) }

// Patch returns the patch version, 7 of 7.4.7.
func (v AppVersion) Patch() int { return int(v % 1000) }

// String returns the version as Telegram Desktop shows it, e.g. 7.4.7.
func (v AppVersion) String() string {
	return fmt.Sprintf("%d.%d.%d", v.Major(), v.Minor(), v.Patch())
}

// readVersion reads the version from the header of a storage file, false if
// the file is not one.
func readVersion(filesystem fs.FS, name string) (_ AppVersion, _ bool, rErr error) {
	f, err := filesystem.Open(name)
	if err != nil {
		return 0, false, errors.Wrap(err, "open")
	}
	defer multierr.AppendInvoke(&rErr, multierr.Close(f))

	var header [8]byte
	if _, err := io.ReadFull(f, header[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return 0, false, nil
		}
		return 0, false, errors.Wrap(err, "read header")
	}
	if [4]byte(header[:4]) != tdesktopFileMagic {
		return 0, false, nil
	}
	return AppVersion(binary.LittleEndian.Uint32(header[4:])), true, nil
}

// accountDir reports whether a path is an account directory of the root:
// 16 hex digits, such as D877F783D5D3EF8C.
func accountDir(p string) bool {
	if len(p) != 16 || strings.Contains(p, "/") {
		return false
	}
	for _, c := range p {
		if !strings.ContainsRune("0123456789ABCDEF", c) {
			return false
		}
	}
	return true
}

// ReadAppVersion returns the newest Telegram Desktop version that wrote a
// storage file of a tdata root, the closest to the version running it.
//
// It reads only the file headers and needs no passcode. Files are written
// at different times, so a single one may be older.
func ReadAppVersion(root fs.FS) (AppVersion, error) {
	var newest AppVersion
	err := fs.WalkDir(root, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// Account files are in the root and in account directories,
			// named by a hash; caches such as user_data are skipped.
			if p != "." && !accountDir(p) {
				return fs.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		v, ok, err := readVersion(root, p)
		if err != nil {
			return errors.Wrap(err, path.Base(p))
		}
		if ok && v > newest {
			newest = v
		}
		return nil
	})
	if err != nil {
		return 0, errors.Wrap(err, "walk")
	}
	if newest == 0 {
		return 0, errors.New("no Telegram Desktop storage files found")
	}
	return newest, nil
}

// ParseAppVersion parses a version as a client reports it in the
// app_version of initConnection, such as "7.4.7" or "7.4.7 x64".
func ParseAppVersion(s string) (AppVersion, error) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0, errors.New("empty app version")
	}
	parts := strings.Split(fields[0], ".")
	if len(parts) < 2 || len(parts) > 3 {
		return 0, errors.Errorf("app version %q is not like 7.4.7", s)
	}
	var v AppVersion
	for i, mul := range []AppVersion{1000000, 1000, 1} {
		if i >= len(parts) {
			break
		}
		n, err := strconv.ParseUint(parts[i], 10, 32)
		if err != nil || n > 999 {
			return 0, errors.Errorf("app version %q is not like 7.4.7", s)
		}
		v += AppVersion(n) * mul
	}
	return v, nil
}

// DowngradeError is returned by CheckAppVersion when a client would run a
// session with an older Telegram Desktop version than the one that last ran
// it, which no real client does.
type DowngradeError struct {
	// Session is the version that last ran the session.
	Session AppVersion
	// Client is the version the client reports.
	Client AppVersion
}

func (e *DowngradeError) Error() string {
	return fmt.Sprintf("session was last run by Telegram Desktop %s, newer than the %s this client reports: "+
		"running it would downgrade the app version; "+
		"update gotd to a layer of Telegram Desktop %s or newer (go run github.com/gotd/td/cmd/layermap check tells which release)",
		e.Session, e.Client, e.Session)
}

// CheckAppVersion returns *DowngradeError if a client that reports the
// app version would run a session last run by a newer Telegram Desktop.
//
// Call it before the session is used, with the version given to
// telegram.DeviceConfig.AppVersion:
//
//	if err := tdesktop.CheckAppVersion(account.AppVersion, device.AppVersion); err != nil {
//		return err // don't run the session
//	}
func CheckAppVersion(session AppVersion, reported string) error {
	client, err := ParseAppVersion(reported)
	if err != nil {
		return err
	}
	if session > client {
		return &DowngradeError{Session: session, Client: client}
	}
	return nil
}
