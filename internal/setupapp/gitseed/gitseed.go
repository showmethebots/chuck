// Package gitseed builds the first commit of a repo as a git pack (#145).
//
// GitHub's API cannot make that commit: on an empty repo its git endpoints
// answer 409, and its contents endpoint makes one commit for each file. So
// the commit is made here and pushed (setupapp.Client.PushFirst). The package
// does no I/O.
package gitseed

import (
	"bytes"
	"compress/zlib"
	"crypto/sha1" // git names its objects by it
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
)

// Author is who a commit is by.
type Author struct{ Name, Email string }

// git's object types, as a pack numbers them.
const (
	typeCommit = 1
	typeTree   = 2
	typeBlob   = 3
)

var typeNames = map[int]string{typeCommit: "commit", typeTree: "tree", typeBlob: "blob"}

// pack collects objects, each once.
type pack struct {
	seen    map[string]bool
	objects int
	body    bytes.Buffer
}

// add puts an object in the pack and returns its id.
func (p *pack) add(typ int, data []byte) ([]byte, error) {
	h := sha1.New()
	_, _ = fmt.Fprintf(h, "%s %d\x00", typeNames[typ], len(data))
	_, _ = h.Write(data)
	id := h.Sum(nil)
	if p.seen[string(id)] {
		return id, nil
	}
	p.seen[string(id)] = true
	p.objects++

	// The type and size: four bits of the size, then seven to a byte.
	size := len(data)
	b := byte(typ<<4 | size&0x0f)
	for size >>= 4; size > 0; size >>= 7 {
		p.body.WriteByte(b | 0x80)
		b = byte(size & 0x7f)
	}
	p.body.WriteByte(b)
	z := zlib.NewWriter(&p.body)
	if _, err := z.Write(data); err != nil {
		return nil, err
	}
	return id, z.Close()
}

// tree adds the files, by path, and the trees that hold them.
func (p *pack) tree(files map[string]string) ([]byte, error) {
	type entry struct {
		mode, name string
		id         []byte
	}
	var entries []entry
	dirs := map[string]map[string]string{}
	for path, content := range files {
		name, rest, under := strings.Cut(path, "/")
		if name == "" || name == "." || name == ".." || strings.EqualFold(name, ".git") || strings.ContainsRune(name, 0) {
			return nil, fmt.Errorf("%q is not a path git can hold", path)
		}
		if under {
			if dirs[name] == nil {
				dirs[name] = map[string]string{}
			}
			dirs[name][rest] = content
			continue
		}
		id, err := p.add(typeBlob, []byte(content))
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{"100644", name, id})
	}
	for _, name := range slices.Sorted(maps.Keys(dirs)) {
		if _, both := files[name]; both {
			return nil, fmt.Errorf("%q is both a file and a directory", name)
		}
		id, err := p.tree(dirs[name])
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry{"40000", name, id})
	}
	// git sorts a directory as if its name ended in a slash.
	key := func(e entry) string {
		if e.mode == "40000" {
			return e.name + "/"
		}
		return e.name
	}
	slices.SortFunc(entries, func(a, b entry) int { return strings.Compare(key(a), key(b)) })
	var data bytes.Buffer
	for _, e := range entries {
		_, _ = fmt.Fprintf(&data, "%s %s\x00", e.mode, e.name)
		data.Write(e.id)
	}
	return p.add(typeTree, data.Bytes())
}

// Commit returns the id of a commit with no parent that holds files, by path,
// and a pack of everything in it.
func Commit(files map[string]string, by Author, at time.Time, message string) (id string, packed []byte, err error) {
	if len(files) == 0 {
		return "", nil, fmt.Errorf("a first commit needs a file")
	}
	if by.Name == "" || by.Email == "" || strings.ContainsAny(by.Name+by.Email, "<>\n\x00") {
		return "", nil, fmt.Errorf("%q <%s> cannot be a commit's author", by.Name, by.Email)
	}
	p := &pack{seen: map[string]bool{}}
	tree, err := p.tree(files)
	if err != nil {
		return "", nil, err
	}
	who := fmt.Sprintf("%s <%s> %d +0000", by.Name, by.Email, at.Unix())
	commit, err := p.add(typeCommit, fmt.Appendf(nil, "tree %x\nauthor %s\ncommitter %s\n\n%s\n", tree, who, who, message))
	if err != nil {
		return "", nil, err
	}

	out := binary.BigEndian.AppendUint32([]byte("PACK"), 2)
	out = binary.BigEndian.AppendUint32(out, uint32(p.objects))
	out = append(out, p.body.Bytes()...)
	sum := sha1.Sum(out)
	return hex.EncodeToString(commit), append(out, sum[:]...), nil
}
