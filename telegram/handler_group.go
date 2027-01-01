package telegram

import "sync"

// handlerGroup counts running update handlers, so that Run can wait for those
// that outlived their connection.
type handlerGroup struct {
	mux    sync.Mutex
	wg     sync.WaitGroup
	closed bool
}

// start reports whether a handler may run: not after wait.
func (g *handlerGroup) start() bool {
	g.mux.Lock()
	defer g.mux.Unlock()
	if g.closed {
		return false
	}
	g.wg.Add(1)
	return true
}

func (g *handlerGroup) done() { g.wg.Done() }

func (g *handlerGroup) wait() {
	g.mux.Lock()
	g.closed = true
	g.mux.Unlock()
	g.wg.Wait()
}
