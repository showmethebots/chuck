package worker

import (
	"net"
	"net/url"
	"strings"

	"github.com/showmethebots/chuck/internal/config"
)

// BaseEgress is what every worker may reach whatever its repo's loop.json
// says: git and gh against GitHub. chuck itself (the run API and the
// Claude proxy) is added from its own URL, and validate gets the dev URL's
// host. Claude Code reaches Anthropic only through chuck, so no Anthropic
// host is listed.
var BaseEgress = []string{
	"github.com",
	"api.github.com",
	"codeload.github.com",
	"objects.githubusercontent.com",
}

// runEgress is a run's allowlist, in the entry syntax of
// egress.ParseAllowlist: BaseEgress, chuck's own host, for validate the
// dev URL's host, then loop.json's egress, without repeats.
func runEgress(chuckURL string, cfg *config.Loop, stage config.Stage) []string {
	out := append([]string(nil), BaseEgress...)
	out = append(out, urlEntry(chuckURL)...)
	if stage == config.StageValidate {
		out = append(out, urlEntry(cfg.Deploy.DevURL)...)
	}
	out = append(out, cfg.Egress...)
	seen := make(map[string]bool, len(out))
	uniq := out[:0]
	for _, e := range out {
		k := strings.TrimSuffix(strings.ToLower(e), ".")
		if seen[k] {
			continue
		}
		seen[k] = true
		uniq = append(uniq, e)
	}
	return uniq
}

// urlEntry is the allowlist entry for a URL's host: the host alone when
// the port is the scheme's default (an entry without a port allows 80 and
// 443), else host:port. A URL with no host gives nothing.
func urlEntry(raw string) []string {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil
	}
	h, p := u.Hostname(), u.Port()
	if p == "" || p == "80" || p == "443" {
		if strings.Contains(h, ":") {
			return []string{"[" + h + "]"}
		}
		return []string{h}
	}
	return []string{net.JoinHostPort(h, p)}
}
