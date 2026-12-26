package doctor

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// pagedReader has one installation with 101 repos over two pages, and
// nothing else: every repo read is a 404.
type pagedReader struct{}

func (pagedReader) Get(_ context.Context, path string) ([]byte, error) {
	repos := func(from, to int) []byte {
		var l []string
		for i := from; i < to; i++ {
			l = append(l, fmt.Sprintf(`{"name":"r%d","owner":{"login":"u","type":"User"}}`, i))
		}
		return []byte(`{"repositories":[` + strings.Join(l, ",") + `]}`)
	}
	switch path {
	case "/user/installations?per_page=100&page=1":
		return []byte(`{"installations":[{"id":1}]}`), nil
	case "/user/installations/1/repositories?per_page=100&page=1":
		return repos(0, 100), nil
	case "/user/installations/1/repositories?per_page=100&page=2":
		return repos(100, 101), nil
	}
	return nil, &StatusError{Status: 404, Path: path}
}

func TestReadAllReadsEveryPage(t *testing.T) {
	s := ReadAll(context.Background(), pagedReader{}, SurveyOptions{})
	if s.ListErr != nil || len(s.Repos) != 101 || s.Repos[100].Name != "r100" {
		t.Fatalf("%d repos, %v", len(s.Repos), s.ListErr)
	}
	// Listed, then not found: unread, so the survey did not finish.
	if s.Repos[0].Report != nil || s.Finished() {
		t.Error("a repo that could not be read has a report")
	}
}
