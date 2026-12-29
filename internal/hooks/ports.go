package hooks

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"
	"time"

	"apistorm/internal/model"
)

// Ports are the extra ports opened for listeners and mock servers.
type Ports struct {
	mu   sync.Mutex
	open map[string]*port
	errs map[string]string
}

type port struct {
	addr string
	num  int
	srv  *http.Server
	ln   net.Listener
}

func NewPorts() *Ports { return &Ports{open: map[string]*port{}, errs: map[string]string{}} }

// Open starts a server, or keeps the running one when the address is the same. Port 0 picks a free one.
func (p *Ports) Open(id, host string, num int, h http.Handler) error {
	if num < 0 || num > 65535 {
		return model.Errf(400, "The port must be between 0 and 65535")
	}
	if host == "" {
		host = "127.0.0.1"
	}
	addr := net.JoinHostPort(host, strconv.Itoa(num))
	p.mu.Lock()
	old := p.open[id]
	p.mu.Unlock()
	if old != nil {
		if old.addr == addr {
			return nil
		}
		p.Close(id)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		msg := err.Error()
		if errors.Is(err, syscall.EADDRINUSE) {
			msg = "Port " + strconv.Itoa(num) + " is already in use"
		} else if errors.Is(err, syscall.EACCES) {
			msg = "No permission to use port " + strconv.Itoa(num)
		}
		p.mu.Lock()
		p.errs[id] = msg
		p.mu.Unlock()
		return model.Errf(409, "%s", msg)
	}
	s := &http.Server{Handler: h, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 65 * time.Second}
	p.mu.Lock()
	p.open[id] = &port{addr, ln.Addr().(*net.TCPAddr).Port, s, ln}
	delete(p.errs, id)
	p.mu.Unlock()
	go func() { _ = s.Serve(ln) }()
	return nil
}

func (p *Ports) Close(id string) {
	p.mu.Lock()
	x := p.open[id]
	delete(p.open, id)
	delete(p.errs, id)
	p.mu.Unlock()
	if x != nil {
		x.ln.Close() // the server may not have it yet, and would then keep the port for a moment
		ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
		defer cancel()
		if x.srv.Shutdown(ctx) != nil {
			x.srv.Close()
		}
	}
}

func (p *Ports) CloseAll() {
	p.mu.Lock()
	ids := make([]string, 0, len(p.open))
	for id := range p.open {
		ids = append(ids, id)
	}
	p.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { p.Close(id) })
	}
	wg.Wait()
}

// State says whether the port is open, and if not, why.
func (p *Ports) State(id string) (running bool, problem string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.open[id] != nil, p.errs[id]
}

// Port is the number of an open port, else 0.
func (p *Ports) Port(id string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if x := p.open[id]; x != nil {
		return x.num
	}
	return 0
}

// Numbers are the open ports.
func (p *Ports) Numbers() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []int
	for _, x := range p.open {
		out = append(out, x.num)
	}
	return out
}
