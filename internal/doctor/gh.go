package doctor

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strconv"
)

// GH reads through the GitHub CLI, as whoever is signed in to it. It
// needs no chuck server and stores no token.
type GH struct {
	// Bin is the gh binary; "gh" when empty.
	Bin string
}

var httpStatusRe = regexp.MustCompile(`HTTP (\d{3})`)

// Get runs `gh api` on path.
func (g GH) Get(ctx context.Context, path string) ([]byte, error) {
	bin := g.Bin
	if bin == "" {
		bin = "gh"
	}
	cmd := exec.CommandContext(ctx, bin, "api", "-H", "Accept: application/vnd.github+json", path)
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		if m := httpStatusRe.FindSubmatch(errb.Bytes()); m != nil {
			n, _ := strconv.Atoi(string(m[1]))
			return nil, &StatusError{Status: n, Path: path}
		}
		return nil, fmt.Errorf("gh api %s: %w", path, err)
	}
	return out.Bytes(), nil
}
