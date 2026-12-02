package mtproto

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestUnanswered(t *testing.T) {
	var u unanswered
	require.Zero(t, u.Bytes())

	u.start(1)
	u.sent(1, 100)
	u.start(2)
	u.sent(2, 10)
	require.Equal(t, int64(110), u.Bytes())

	// A resend replaces the size of the previous write.
	u.sent(1, 120)
	require.Equal(t, int64(130), u.Bytes())

	u.done(1)
	require.Equal(t, int64(10), u.Bytes())

	// A write after done is not counted.
	u.sent(1, 100)
	require.Equal(t, int64(10), u.Bytes())
	u.done(1)
	u.done(2)
	require.Zero(t, u.Bytes())
}
