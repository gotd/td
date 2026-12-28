package exchange

import (
	"context"
	"math/big"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zaptest"

	"github.com/gotd/log/logzap"
	"github.com/gotd/td/testutil"
	"github.com/gotd/td/transport"
)

// pqRNG is a ServerRNG that sends the given pq.
type pqRNG struct {
	TestServerRNG
	pq *big.Int
}

func (r pqRNG) PQ() (*big.Int, error) { return r.pq, nil }

// TestClientExchangeBadPQ checks that a prime pq, or one below 4, fails the
// exchange: resPQ is not encrypted, and crypto.DecomposePQ never returns for a
// prime and panics for 0 and 1.
func TestClientExchangeBadPQ(t *testing.T) {
	for _, tt := range []struct {
		name    string
		pq      *big.Int
		wantErr bool
	}{
		{name: "zero", pq: big.NewInt(0), wantErr: true},
		{name: "one", pq: big.NewInt(1), wantErr: true},
		{name: "small prime", pq: big.NewInt(3), wantErr: true},
		{name: "largest 63-bit prime", pq: big.NewInt(1<<63 - 25), wantErr: true},
		{name: "too big", pq: new(big.Int).Lsh(big.NewInt(1), 64), wantErr: true},
		{name: "smallest valid", pq: big.NewInt(4)},
		{name: "valid", pq: big.NewInt(0x17ED48941A08F981)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const dc = 2
			log := zaptest.NewLogger(t)
			privateKey := PrivateKey{RSA: testutil.RSAPrivateKey()}
			client, server := transport.Intermediate.Pipe()

			s := NewExchanger(server, dc).
				WithLogger(logzap.New(log.Named("server"))).
				WithRand(testutil.Rand([]byte("bad-pq-test-server"))).
				Server(privateKey)
			s.rng = pqRNG{TestServerRNG: TestServerRNG{rand: s.rand}, pq: tt.pq}
			done := make(chan struct{})
			go func() {
				defer close(done)
				_, _ = s.Run(context.Background())
			}()
			t.Cleanup(func() {
				_ = client.Close()
				_ = server.Close()
				<-done
			})

			c := NewExchanger(client, dc).
				WithLogger(logzap.New(log.Named("client"))).
				WithRand(testutil.Rand([]byte("bad-pq-test-client"))).
				Client([]PublicKey{privateKey.Public()})
			result := make(chan error, 1)
			go func() {
				_, err := c.Run(context.Background())
				result <- err
			}()

			select {
			case err := <-result:
				if tt.wantErr {
					require.ErrorContains(t, err, "server provided bad pq")
					return
				}
				require.NoError(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("exchange hangs")
			}
		})
	}
}
