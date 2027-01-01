package updates

import (
	"context"
	"errors"
	"testing"

	"github.com/gotd/log/logzap"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"
)

func TestSequenceBox(t *testing.T) {
	var (
		state   int
		updates []update
	)

	ctx := context.Background()
	box := newSequenceBox(sequenceConfig{
		InitialState: 3,
		Apply: func(ctx context.Context, s int, u []update) error {
			state = s
			updates = append(updates, u...)
			return nil
		},
		Logger: logzap.New(zaptest.NewLogger(t)),
	})

	require.Nil(t, box.Handle(ctx, update{
		Value: 1,
		State: 2,
		Count: 1,
	}))
	require.Zero(t, state)
	require.Empty(t, updates)
	require.Empty(t, box.pending)

	require.Nil(t, box.Handle(ctx, update{
		Value: 1,
		State: 3,
		Count: 1,
	}))
	require.Zero(t, state)
	require.Empty(t, updates)
	require.Empty(t, box.pending)

	require.Nil(t, box.Handle(ctx, update{
		Value: 1,
		State: 4,
		Count: 1,
	}))
	require.Equal(t, 4, state)
	require.Equal(t, []update{{Value: 1, State: 4, Count: 1}}, updates)
	require.Empty(t, box.pending)
	updates = nil

	require.Nil(t, box.Handle(ctx, update{
		Value: 1,
		State: 6,
		Count: 1,
	}))
	require.Equal(t, 4, state)
	require.Empty(t, updates)
	require.Equal(t, []update{{Value: 1, State: 6, Count: 1}}, box.pending)

	require.Nil(t, box.Handle(ctx, update{
		Value: 2,
		State: 5,
		Count: 1,
	}))
	require.Equal(t, 6, state)
	require.Equal(t, []update{{Value: 2, State: 5, Count: 1}, {Value: 1, State: 6, Count: 1}}, updates)
	require.Empty(t, box.pending)
	updates = nil

	require.Nil(t, box.Handle(ctx, update{
		Value: 3,
		State: 8,
		Count: 1,
	}))
	require.Equal(t, 6, state)
	require.Empty(t, updates)
	require.Equal(t, []update{{Value: 3, State: 8, Count: 1}}, box.pending)
	<-box.gapTimeout.C

	require.Equal(t, []gap{{from: 6, to: 7}}, box.gaps.gaps)
	box.gaps.Clear()
	require.False(t, box.gaps.Has())
}

func TestSequenceBoxApplyPending(t *testing.T) {
	tests := []struct {
		InitialState int
		Pending      []update
		PendingAfter []update
		Applied      []update
	}{
		{
			InitialState: 5,
			Pending: []update{
				{Value: 1, State: 3, Count: 1},
				{Value: 1, State: 4, Count: 1},
				{Value: 1, State: 1, Count: 1},
			},
			PendingAfter: []update{},
			Applied:      []update{},
		},
		{
			InitialState: 5,
			Pending: []update{
				{Value: 1, State: 3, Count: 1},
				{Value: 1, State: 8, Count: 1},
				{Value: 1, State: 7, Count: 1},
				{Value: 1, State: 4, Count: 1},
				{Value: 1, State: 1, Count: 1},
			},
			PendingAfter: []update{
				{1, 7, 1, entities{}},
				{1, 8, 1, entities{}},
			},
			Applied: []update{},
		},
		{
			InitialState: 5,
			Pending: []update{
				{Value: 1, State: 8, Count: 1},
				{Value: 1, State: 7, Count: 1},
			},
			PendingAfter: []update{
				{1, 7, 1, entities{}},
				{Value: 1, State: 8, Count: 1},
			},
			Applied: []update{},
		},
		{
			InitialState: 5,
			Pending: []update{
				{Value: 1, State: 3, Count: 1},
				{Value: 3, State: 7, Count: 1},
				{Value: 2, State: 6, Count: 1},
				{Value: 4, State: 9, Count: 1},
				{Value: 1, State: 4, Count: 1},
				{Value: 1, State: 1, Count: 1},
			},
			PendingAfter: []update{
				{Value: 4, State: 9, Count: 1},
			},
			Applied: []update{
				{Value: 2, State: 6, Count: 1},
				{Value: 3, State: 7, Count: 1},
			},
		},
	}

	for _, test := range tests {
		applied := make([]update, 0)
		var applyErr error
		box := newSequenceBox(sequenceConfig{
			InitialState: test.InitialState,
			Apply: func(_ context.Context, s int, u []update) error {
				require.Equal(t, test.Applied, u)
				require.NotEmpty(t, u)
				require.Equal(t, u[len(u)-1].State, s)
				if applyErr != nil {
					return applyErr
				}
				applied = append(applied, u...)
				return nil
			},
			Logger: logzap.New(zaptest.NewLogger(t)),
		})

		box.pending = test.Pending
		if len(test.Applied) > 0 {
			// A failed apply keeps the pending updates and the state.
			pending := append([]update(nil), box.pending...)
			applyErr = errors.New("apply failed")
			require.ErrorIs(t, box.applyPending(context.Background()), applyErr)
			require.ElementsMatch(t, pending, box.pending)
			require.Equal(t, test.InitialState, box.State())
			require.Empty(t, applied)
			applyErr = nil
		}
		require.NoError(t, box.applyPending(context.TODO()))
		require.Equal(t, test.PendingAfter, box.pending)
		require.Equal(t, test.Applied, applied)
		if len(test.Applied) > 0 {
			require.Equal(t, test.Applied[len(test.Applied)-1].State, box.State())
		}
	}
}

// Apply may re-enter the box through a nested getDifference (resyncPending):
// pending updates must still be trimmed consistently.
func TestSequenceBoxApplyPendingReentrant(t *testing.T) {
	var box *sequenceBox
	var applied []update
	box = newSequenceBox(sequenceConfig{
		InitialState: 5,
		Apply: func(ctx context.Context, s int, u []update) error {
			applied = append(applied, u...)
			return box.resyncPending(ctx)
		},
		Logger: logzap.New(zaptest.NewLogger(t)),
	})
	box.pending = []update{
		{Value: 1, State: 6, Count: 1},
		{Value: 2, State: 9, Count: 1},
	}
	require.NoError(t, box.applyPending(context.Background()))
	require.Equal(t, []update{{Value: 1, State: 6, Count: 1}}, applied)
	require.Equal(t, []update{{Value: 2, State: 9, Count: 1}}, box.pending)
	require.Equal(t, 6, box.State())
}

// An update with a pts but no pts_count, such as updateReadChannelInbox, takes
// no place in the sequence. When it arrives ahead of the message it covers, it
// waits on the gap; the difference then brings the message and sets the state
// to exactly the update's pts. The update is still due, not delivered by the
// difference, so it must be applied rather than dropped.
func TestSequenceBoxResyncPendingAppliesZeroCountUpdateAtState(t *testing.T) {
	ctx := context.Background()
	var applied []update
	box := newSequenceBox(sequenceConfig{
		InitialState: 10,
		Apply: func(ctx context.Context, s int, u []update) error {
			applied = append(applied, u...)
			return nil
		},
		Logger: logzap.New(zaptest.NewLogger(t)),
	})

	readMarker := update{Value: "read", State: 11, Count: 0}
	require.NoError(t, box.Handle(ctx, readMarker))
	require.Empty(t, applied)
	require.Equal(t, []update{readMarker}, box.pending)

	// The difference delivered the message at pts 11.
	box.SetState(11, "difference")
	require.NoError(t, box.resyncPending(ctx))

	require.Equal(t, []update{readMarker}, applied)
	require.Empty(t, box.pending)
	require.Equal(t, 11, box.State())
}

// A zero-count update below the state set by a difference is outdated and is
// dropped, like any update the difference already covers.
func TestSequenceBoxResyncPendingDropsZeroCountUpdateBelowState(t *testing.T) {
	ctx := context.Background()
	var applied []update
	box := newSequenceBox(sequenceConfig{
		InitialState: 10,
		Apply: func(ctx context.Context, s int, u []update) error {
			applied = append(applied, u...)
			return nil
		},
		Logger: logzap.New(zaptest.NewLogger(t)),
	})

	require.NoError(t, box.Handle(ctx, update{Value: "read", State: 11, Count: 0}))

	box.SetState(12, "difference")
	require.NoError(t, box.resyncPending(ctx))

	require.Empty(t, applied)
	require.Empty(t, box.pending)
	require.Equal(t, 12, box.State())
}
