package tgtest

import (
	"sync"
	"testing"

	"github.com/gotd/td/crypto"
)

// Sessions are added by key exchanges and read by other connections at the
// same time.
func TestUsersSessionsConcurrent(t *testing.T) {
	u := newUsers()
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				var key crypto.AuthKey
				key.Value[0] = byte(i)
				key.Value[1] = byte(j)
				u.addSession(key.Value.WithID())
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				u.getSession([8]byte{byte(i), byte(j)})
			}
		}()
	}
	wg.Wait()
}
