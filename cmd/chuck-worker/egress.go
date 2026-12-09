package main

import (
	"bytes"
	"encoding/json"
	"os/exec"

	"github.com/showmethebots/chuck/internal/egress"
)

// proxyEnv points well-behaved tools (git, gh, curl, npm, Go, Claude
// Code, and Node's fetch with NODE_USE_ENV_PROXY) at the egress proxy.
// Inside the namespace a tool that ignores it has no route out at all.
// Loopback is exempt: the proxy refuses it, a test suite's own local
// server is reachable only directly, and a direct connection in the
// namespace reaches nothing but the namespace's own loopback.
func proxyEnv(proxy string) []string {
	return []string{
		"HTTPS_PROXY=" + proxy, "https_proxy=" + proxy,
		"HTTP_PROXY=" + proxy, "http_proxy=" + proxy,
		"NO_PROXY=" + noProxy, "no_proxy=" + noProxy,
		"NODE_USE_ENV_PROXY=1",
	}
}

// noProxy is the namespace's loopback.
const noProxy = "localhost,127.0.0.1,::1"

// startCmd starts cmd where the run's commands run: inside the egress
// namespace when confined.
func (w *runner) startCmd(cmd *exec.Cmd) error {
	if w.start != nil {
		return w.start(cmd)
	}
	return cmd.Start()
}

// runCmd is startCmd then Wait.
func (w *runner) runCmd(cmd *exec.Cmd) error {
	if err := w.startCmd(cmd); err != nil {
		return err
	}
	return cmd.Wait()
}

// egressEvent records a refused request: in the log tail every verdict
// carries, and for validate in evidence/egress.log. Allowed requests are
// not logged.
func (w *runner) egressEvent(e egress.Event) {
	if e.Reason == "" {
		return
	}
	verb := "refused"
	if e.Allowed {
		verb = "would refuse (report-only, let through)"
	}
	w.logf("egress: %s %s %s:%d: %s", verb, e.Method, e.Host, e.Port, e.Reason)
	w.egressMu.Lock()
	defer w.egressMu.Unlock()
	if len(w.refused) < maxRefused {
		w.refused = append(w.refused, e)
	}
}

// maxRefused bounds the refusals kept for evidence/egress.log.
const maxRefused = 1000

// egressEvidence is evidence/egress.log: the refusals, one JSON object
// per line, built in memory so nothing claude or the repo put under
// evidence/ can stand in for it. It is nil when there were none.
func (w *runner) egressEvidence() []byte {
	w.egressMu.Lock()
	refused := append([]egress.Event(nil), w.refused...)
	w.egressMu.Unlock()
	if len(refused) == 0 {
		return nil
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, e := range refused {
		_ = enc.Encode(e)
	}
	return buf.Bytes()
}
