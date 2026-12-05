package session

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"net"
	"strconv"
	"strings"

	"github.com/go-faster/errors"

	"github.com/gotd/td/crypto"
	"github.com/gotd/td/telegram/dcs"
)

// StringSession decodes a session string of Telethon, Pyrogram, GramJS or
// gogram, telling the format by its shape. Use the function of the format
// when it is known.
func StringSession(s string) (*Data, error) {
	s = strings.TrimSpace(s)
	switch {
	case strings.HasPrefix(s, gogramPrefix), strings.HasPrefix(s, gogramPrefixLegacy):
		return GogramSession(s)
	case strings.HasPrefix(s, "1"):
		// Telethon (URL-safe base64, fixed layout) or GramJS (standard
		// base64, an address of any length).
		if d, err := GramJSSession(s); err == nil {
			return d, nil
		}
		return TelethonSession(s)
	default:
		return PyrogramSession(s)
	}
}

func dataFromKey(dc int, addr string, rawKey []byte) (*Data, error) {
	if len(rawKey) != 256 {
		return nil, errors.Errorf("auth key of %d bytes, expected 256", len(rawKey))
	}
	var key crypto.Key
	copy(key[:], rawKey)
	id := key.WithID().ID
	return &Data{DC: dc, Addr: addr, AuthKey: key[:], AuthKeyID: id[:]}, nil
}

// dcAddr returns the address of a DC from the built-in list.
func dcAddr(dc int, test bool) (string, error) {
	list := dcs.Prod()
	if test {
		list = dcs.Test()
	}
	for _, opt := range list.Options {
		if opt.ID != dc || opt.TCPObfuscatedOnly || opt.CDN || opt.MediaOnly || opt.Ipv6 {
			continue
		}
		return net.JoinHostPort(opt.IPAddress, strconv.Itoa(opt.Port)), nil
	}
	return "", errors.Errorf("unknown DC %d", dc)
}

// dcByIP returns the DC of an address from the built-in list.
func dcByIP(ip string) (int, bool) {
	for _, list := range []dcs.List{dcs.Prod(), dcs.Test()} {
		for _, opt := range list.Options {
			if opt.IPAddress == ip {
				return opt.ID, true
			}
		}
	}
	return 0, false
}

// Pyrogram string sessions: base64url without padding of
// struct ">BI?256sQ?" (dc_id, api_id, test_mode, auth_key, user_id, is_bot);
// the old formats, told by the length of the string, lack api_id and have
// a 32-bit (">B?256sI?") or 64-bit (">B?256sQ?") user_id.
//
// See pyrogram/storage/storage.py and memory_storage.py.
const (
	pyrogramSize        = 1 + 4 + 1 + 256 + 8 + 1
	pyrogramOldSize     = 1 + 1 + 256 + 4 + 1
	pyrogramOldSize64   = 1 + 1 + 256 + 8 + 1
	pyrogramOldString   = 351
	pyrogramOldString64 = 356
)

// PyrogramSession decodes a session string of Pyrogram (and its forks) to
// the Data, with the address of its DC from the built-in list. The string
// has no server salt or config.
func PyrogramSession(s string) (*Data, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, errors.Wrap(err, "decode base64")
	}
	var (
		dc     int
		test   bool
		key    []byte
		userID int64
	)
	switch {
	case len(s) == pyrogramOldString && len(raw) == pyrogramOldSize:
		dc, test, key = int(raw[0]), raw[1] != 0, raw[2:258]
		userID = int64(binary.BigEndian.Uint32(raw[258:262]))
	case len(s) == pyrogramOldString64 && len(raw) == pyrogramOldSize64:
		dc, test, key = int(raw[0]), raw[1] != 0, raw[2:258]
		userID = int64(binary.BigEndian.Uint64(raw[258:266]))
	case len(raw) == pyrogramSize:
		dc, test, key = int(raw[0]), raw[5] != 0, raw[6:262]
		userID = int64(binary.BigEndian.Uint64(raw[262:270]))
	default:
		return nil, errors.Errorf("pyrogram session of %d bytes", len(raw))
	}
	addr, err := dcAddr(dc, test)
	if err != nil {
		return nil, err
	}
	d, err := dataFromKey(dc, addr, key)
	if err != nil {
		return nil, err
	}
	d.UserID = userID
	return d, nil
}

// GramJSSession decodes a StringSession of GramJS: "1" and standard base64
// of the DC (1 byte), the length of the address (2 bytes, big endian), the
// address, the port (2 bytes, big endian) and the auth key.
//
// See gramjs/sessions/StringSession.ts.
func GramJSSession(s string) (*Data, error) {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "1") {
		return nil, errors.New("not a GramJS session: no version 1")
	}
	raw, err := base64.StdEncoding.DecodeString(s[1:])
	if err != nil {
		return nil, errors.Wrap(err, "decode base64")
	}
	if len(raw) < 1+2+2+256 {
		return nil, errors.Errorf("gramjs session of %d bytes", len(raw))
	}
	n := int(binary.BigEndian.Uint16(raw[1:3]))
	if n == 0 || n > 100 || len(raw) != 1+2+n+2+256 {
		return nil, errors.New("not a GramJS session: bad address length")
	}
	host := string(raw[3 : 3+n])
	if net.ParseIP(host) == nil {
		return nil, errors.Errorf("not a GramJS session: address %q", host)
	}
	port := binary.BigEndian.Uint16(raw[3+n : 5+n])
	return dataFromKey(int(raw[0]), net.JoinHostPort(host, strconv.Itoa(int(port))), raw[5+n:])
}

// gogram session strings, see gogram internal/session/string.go.
const (
	gogramPrefix       = "1BvE"
	gogramPrefixLegacy = "1BvX"
)

// GogramSession decodes a session string of gogram: "1BvE" and base64url
// of JSON, or the legacy "1BvX" format. Its DC is found by the address
// when the string has none.
func GogramSession(s string) (*Data, error) {
	s = strings.TrimSpace(s)
	var v struct {
		Key  []byte `json:"key"`
		DcID int    `json:"dc_id"`
		Addr string `json:"ip_addr"`
	}
	switch {
	case strings.HasPrefix(s, gogramPrefix):
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, gogramPrefix))
		if err != nil {
			return nil, errors.Wrap(err, "decode base64")
		}
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, errors.Wrap(err, "decode json")
		}
	case strings.HasPrefix(s, gogramPrefixLegacy):
		raw, err := base64.RawURLEncoding.DecodeString(strings.TrimPrefix(s, gogramPrefixLegacy))
		if err != nil {
			return nil, errors.Wrap(err, "decode base64")
		}
		if err := decodeGogramLegacy(raw, &v.Key, &v.DcID, &v.Addr); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("not a gogram session")
	}
	host, port, err := net.SplitHostPort(v.Addr)
	if err != nil {
		host, port = v.Addr, "443"
	}
	if net.ParseIP(host) == nil {
		return nil, errors.Errorf("gogram session address %q", v.Addr)
	}
	dc := v.DcID
	if dc == 0 {
		var ok bool
		if dc, ok = dcByIP(host); !ok {
			return nil, errors.Errorf("unknown DC of %s", host)
		}
	}
	return dataFromKey(dc, net.JoinHostPort(host, port), v.Key)
}

// decodeGogramLegacy decodes key, ":_:" (or "::"), an 8-byte key hash,
// the separator, the address, the separator, the DC, the separator, the
// app id.
func decodeGogramLegacy(raw []byte, key *[]byte, dc *int, addr *string) error {
	const keySize, hashSize = 256, 8
	for _, sep := range []string{":_:", "::"} {
		hashStart := keySize + len(sep)
		hashEnd := hashStart + hashSize
		if len(raw) < hashEnd+len(sep) ||
			string(raw[keySize:hashStart]) != sep ||
			string(raw[hashEnd:hashEnd+len(sep)]) != sep {
			continue
		}
		rest := string(raw[hashEnd+len(sep):])
		appStart := strings.LastIndex(rest, sep)
		if appStart < 0 {
			break
		}
		dcStart := strings.LastIndex(rest[:appStart], sep)
		if dcStart < 0 {
			break
		}
		id, err := strconv.Atoi(rest[dcStart+len(sep) : appStart])
		if err != nil {
			return errors.Wrap(err, "dc")
		}
		*key, *dc, *addr = raw[:keySize], id, rest[:dcStart]
		return nil
	}
	return errors.New("invalid legacy gogram session")
}
