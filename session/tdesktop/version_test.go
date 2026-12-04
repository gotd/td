package tdesktop

import (
	"encoding/binary"
	"testing"
	"testing/fstest"

	"github.com/stretchr/testify/require"
)

func TestAppVersion(t *testing.T) {
	v := AppVersion(7004007)
	require.Equal(t, "7.4.7", v.String())
	require.Equal(t, 7, v.Major())
	require.Equal(t, 4, v.Minor())
	require.Equal(t, 7, v.Patch())
	require.Equal(t, "1.10.0", AppVersion(1010000).String())
}

func TestReadAppVersion(t *testing.T) {
	file := func(version uint32) *fstest.MapFile {
		data := append([]byte("TDF$"), binary.LittleEndian.AppendUint32(nil, version)...)
		return &fstest.MapFile{Data: append(data, make([]byte, 32)...)}
	}
	root := fstest.MapFS{
		"key_datas":               file(7004004),
		"settingss":               file(7004006),
		"D877F783D5D3EF8Cs":       file(7004005),
		"D877F783D5D3EF8C/maps":   file(7004007),
		"D877F783D5D3EF8C/x/deep": file(9000000),
		"user_data/cache/0":       file(9000000),
		"shortcuts-default.json":  {Data: []byte("[]")},
		"tiny":                    {Data: []byte("TD")},
	}
	v, err := ReadAppVersion(root)
	require.NoError(t, err)
	require.Equal(t, AppVersion(7004007), v)

	_, err = ReadAppVersion(fstest.MapFS{"a.json": {Data: []byte("{}")}})
	require.Error(t, err)
}

func TestParseAppVersion(t *testing.T) {
	for s, want := range map[string]AppVersion{
		"7.4.7":     7004007,
		"7.4.7 x64": 7004007,
		"7.4":       7004000,
		"1.10.12":   1010012,
	} {
		v, err := ParseAppVersion(s)
		require.NoError(t, err, s)
		require.Equal(t, want, v, s)
	}
	for _, s := range []string{"", "7", "7.4.7.1", "7.x.1", "7.1000.0", "x64"} {
		_, err := ParseAppVersion(s)
		require.Error(t, err, s)
	}
}

func TestCheckAppVersion(t *testing.T) {
	require.NoError(t, CheckAppVersion(7004006, "7.4.7 x64"))
	require.NoError(t, CheckAppVersion(7004007, "7.4.7"))

	err := CheckAppVersion(7005000, "7.4.7 x64")
	var downgrade *DowngradeError
	require.ErrorAs(t, err, &downgrade)
	require.Equal(t, AppVersion(7005000), downgrade.Session)
	require.Equal(t, AppVersion(7004007), downgrade.Client)
	require.Contains(t, err.Error(), "Telegram Desktop 7.5.0, newer than the 7.4.7")

	require.Error(t, CheckAppVersion(7004007, "dev"))
}
