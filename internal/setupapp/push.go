package setupapp

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
)

const (
	zeroID = "0000000000000000000000000000000000000000"
	// maxReason caps what git says of a refused push: which rules refused
	// it takes a few lines.
	maxReason = 1000
)

// ErrNotEmpty is a repo PushFirst will not push to. Nothing was pushed.
var ErrNotEmpty = errors.New("the repo already has a commit")

// PushFirst pushes pack, whose commit has no parent, as branch of a repo that
// has no branch or tag yet, over git's own HTTP protocol, as the person. It
// can only create the branch: it never moves one, and refuses a repo that
// holds anything.
func (c *Client) PushFirst(ctx context.Context, owner, repo, branch, commit string, pack []byte) error {
	if c.token == "" {
		return errors.New("the apply this client was made for has ended")
	}
	path := "/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + ".git"
	refs, err := c.git(ctx, http.MethodGet, path+"/info/refs?service=git-receive-pack", nil)
	if err != nil {
		return err
	}
	caps, err := emptyRepo(refs)
	if err != nil {
		return err
	}
	for _, need := range []string{"report-status", "side-band-64k"} {
		if !slices.Contains(caps, need) {
			return fmt.Errorf("GitHub's git server does not offer %s", need)
		}
	}
	for _, have := range caps {
		if f, ok := strings.CutPrefix(have, "object-format="); ok && f != "sha1" {
			return fmt.Errorf("the repo names its objects by %s, and chuck writes only sha1", f)
		}
	}

	ref := "refs/heads/" + branch
	line := zeroID + " " + commit + " " + ref + "\x00 report-status side-band-64k agent=chuck"
	body := fmt.Appendf(nil, "%04x%s0000", len(line)+4, line)
	answer, err := c.git(ctx, http.MethodPost, path+"/git-receive-pack", append(body, pack...))
	if err != nil {
		return err
	}
	return pushed(answer, ref)
}

// git calls github.com's git server as the person and returns its answer.
func (c *Client) git(ctx context.Context, method, path string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, base(c.app.GitHubURL, "https://github.com")+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.SetBasicAuth("x-access-token", c.token)
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/x-git-receive-pack-request")
		req.Header.Set("Accept", "application/x-git-receive-pack-result")
	}
	resp, err := c.app.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, maxReason))
		path, _, _ = strings.Cut(path, "?")
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: plain(string(b))}
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxBody))
}

// packet reads one of git's length-prefixed lines; flush is the empty one
// that ends a list.
func packet(r *bufio.Reader) (line []byte, flush bool, err error) {
	var head [4]byte
	if _, err := io.ReadFull(r, head[:]); err != nil {
		return nil, false, err
	}
	n, err := strconv.ParseUint(string(head[:]), 16, 16)
	switch {
	case err != nil || n > 0 && n < 4:
		return nil, false, errors.New("GitHub's git server sent something git does not")
	case n == 0:
		return nil, true, nil
	}
	line = make([]byte, n-4)
	_, err = io.ReadFull(r, line)
	return line, false, err
}

// emptyRepo reads what a repo offers a push, and returns the server's
// capabilities. It fails with ErrNotEmpty if the repo has any ref.
func emptyRepo(refs []byte) ([]string, error) {
	r := bufio.NewReader(bytes.NewReader(refs))
	bad := errors.New("GitHub's git server did not list the repo's branches")
	if service, _, err := packet(r); err != nil || strings.TrimSpace(string(service)) != "# service=git-receive-pack" {
		return nil, bad
	}
	if _, flush, err := packet(r); err != nil || !flush {
		return nil, bad
	}
	first, flush, err := packet(r)
	if err != nil || flush {
		return nil, bad
	}
	ref, caps, ok := strings.Cut(strings.TrimSuffix(string(first), "\n"), "\x00")
	if !ok {
		return nil, bad
	}
	// With no ref, git names this one so as to have a line to list the
	// capabilities on.
	if ref != zeroID+" capabilities^{}" {
		return nil, ErrNotEmpty
	}
	return strings.Fields(caps), nil
}

// pushed reads the answer to a push: nil only if git says the ref was made.
func pushed(answer []byte, ref string) error {
	var report, said bytes.Buffer
	r := bufio.NewReader(bytes.NewReader(answer))
	for {
		line, flush, err := packet(r)
		if flush || errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return fmt.Errorf("the push: %w", err)
		}
		if len(line) == 0 {
			continue
		}
		// The first byte says which stream the rest belongs to.
		switch line[0] {
		case 1:
			report.Write(line[1:])
		default:
			said.Write(line[1:])
		}
	}
	why := "GitHub did not say the push worked"
	r = bufio.NewReader(&report)
	unpacked, made := false, false
	for {
		line, flush, err := packet(r)
		if flush || err != nil {
			break
		}
		s := strings.TrimSpace(string(line))
		switch reason, refused := strings.CutPrefix(s, "ng "+ref+" "); {
		case s == "unpack ok":
			unpacked = true
		case s == "ok "+ref:
			made = true
		case refused || strings.HasPrefix(s, "unpack "):
			why = "GitHub refused the push: " + plain(reason)
		}
	}
	if unpacked && made {
		return nil
	}
	if s := plain(said.String()); s != "" {
		why += "\n" + s
	}
	return errors.New(why)
}

// plain is text GitHub sent that is safe to print in a terminal, clipped,
// with no blank line.
func plain(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == '\n' || unicode.IsPrint(r) {
			return r
		}
		return -1
	}, strings.ToValidUTF8(s, ""))
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	s = strings.Join(lines, "\n")
	if len(s) > maxReason {
		s = strings.ToValidUTF8(s[:maxReason], "")
	}
	return s
}
