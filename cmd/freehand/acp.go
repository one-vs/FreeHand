package main

import (
	"errors"
	"os"
	"os/signal"
	"sync"
	"syscall"

	"github.com/one-vs/freehand-go/internal/acp"
	"github.com/one-vs/freehand-go/internal/config"
	"github.com/one-vs/freehand-go/internal/control"
	"github.com/one-vs/freehand-go/internal/home"
	"github.com/one-vs/freehand-go/internal/session"
)

// acpBackend makes and opens sessions for an ACP client.
type acpBackend struct{ overrides *config.Doc }

func (b acpBackend) Create(cwd string) (string, error) {
	return session.Create(cwd, session.CreateOptions{Interactive: true, Overrides: b.overrides})
}

func (b acpBackend) Open(dir, cwd string) (acp.Controller, error) {
	if lock := home.Session(dir).Lock(); fileExists(lock) {
		l, err := home.TryLock(lock)
		if errors.Is(err, home.ErrLocked) {
			return nil, acp.ErrElsewhere
		}
		if err == nil {
			_ = l.Unlock()
		}
	}
	c, err := control.Open(dir, cwd)
	if err != nil {
		return nil, err
	}
	return &acpSession{c: c}, nil
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

// acpSession is an open session as the ACP agent drives it.
type acpSession struct{ c *control.Session }

func (s *acpSession) Dir() string                         { return s.c.Dir }
func (s *acpSession) Fresh() bool                         { return s.c.Fresh() }
func (s *acpSession) SetMCP(names []string, re string)    { s.c.SetMCP(names, re) }
func (s *acpSession) Interrupt()                          { _ = s.c.Interrupt() }
func (s *acpSession) Close()                              { s.c.Close() }
func (s *acpSession) History() []acp.Event                { return toACP(control.History(s.c.Dir)) }
func (s *acpSession) CredentialsProblem() string          { return s.c.CredentialsProblem() }
func (s *acpSession) Subscribe(fn func(acp.Event)) func() { return s.subscribe(fn) }

func toACP(evs []control.Event) []acp.Event {
	out := make([]acp.Event, len(evs))
	for i, e := range evs {
		out[i] = acp.Event(e)
	}
	return out
}

func (s *acpSession) subscribe(fn func(acp.Event)) func() {
	sub, _, _, _ := s.c.Events.Subscribe(nil)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev := range sub.C() {
			fn(acp.Event(ev))
		}
	}()
	var once sync.Once
	return func() { once.Do(func() { sub.Close(); <-done }) }
}

func (s *acpSession) Send(text string, images []acp.Image) (<-chan struct{}, error) {
	done := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(done) }) }
	stop := s.subscribe(func(ev acp.Event) {
		if ev["type"] == "idle" {
			finish()
		}
	})
	imgs := make([]control.Image, len(images))
	for i, im := range images {
		imgs[i] = control.Image{Name: im.Name, Data: im.Data}
	}
	result, err := s.c.Send(text, imgs, "steer")
	if err != nil {
		stop()
		var refused *control.Error
		if errors.As(err, &refused) {
			return nil, errors.Join(acp.ErrBusy, err)
		}
		return nil, err
	}
	if result != "started" {
		stop()
		return nil, errors.Join(acp.ErrBusy, errors.New("a turn is already running in this session"))
	}
	go func() { <-done; stop() }()
	return done, nil
}

func (a *app) cmdACP(p *args) int {
	in := os.Stdin
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	defer signal.Stop(sig)
	go func() {
		if _, ok := <-sig; ok {
			_ = in.Close() // Run ends at the end of its input
		}
	}()
	return acp.Run(acpBackend{overrides: overridesOf(p)}, a.stdin, a.stdout)
}
