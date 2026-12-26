package web

import "strings"

// diffLine is one line of a file's change: Op is " ", "+", "-" or "\" for
// the note that a file does not end in a newline.
type diffLine struct{ Op, Text string }

// diffCells bounds the table a diff builds. Past it the changed middle is
// shown as all removed and then all added.
const diffCells = 4_000_000

func diffSplit(s string) []string {
	if s == "" {
		return nil
	}
	l := strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	if !strings.HasSuffix(s, "\n") {
		// Part of the last line, so that adding or dropping the final
		// newline shows as a change.
		l[len(l)-1] += "\x00"
	}
	return l
}

// lineDiff is the change from old to new, every unchanged line included.
func lineDiff(old, new string) []diffLine {
	a, b := diffSplit(old), diffSplit(new)
	var out []diffLine
	emit := func(op string, lines ...string) {
		for _, t := range lines {
			t, open := strings.CutSuffix(t, "\x00")
			out = append(out, diffLine{op, t})
			if open {
				out = append(out, diffLine{`\`, "No newline at end of file"})
			}
		}
	}
	pre := 0
	for pre < len(a) && pre < len(b) && a[pre] == b[pre] {
		pre++
	}
	end := 0
	for end < len(a)-pre && end < len(b)-pre && a[len(a)-1-end] == b[len(b)-1-end] {
		end++
	}
	emit(" ", a[:pre]...)
	x, y := a[pre:len(a)-end], b[pre:len(b)-end]
	if (len(x)+1)*(len(y)+1) > diffCells {
		emit("-", x...)
		emit("+", y...)
	} else {
		// n[i][j] is the longest common subsequence of x[i:] and y[j:].
		n := make([][]int, len(x)+1)
		for i := range n {
			n[i] = make([]int, len(y)+1)
		}
		for i := len(x) - 1; i >= 0; i-- {
			for j := len(y) - 1; j >= 0; j-- {
				if x[i] == y[j] {
					n[i][j] = n[i+1][j+1] + 1
				} else {
					n[i][j] = max(n[i+1][j], n[i][j+1])
				}
			}
		}
		i, j := 0, 0
		for i < len(x) || j < len(y) {
			switch {
			case i < len(x) && j < len(y) && x[i] == y[j]:
				emit(" ", x[i])
				i, j = i+1, j+1
			case i < len(x) && (j == len(y) || n[i+1][j] >= n[i][j+1]):
				emit("-", x[i])
				i++
			default:
				emit("+", y[j])
				j++
			}
		}
	}
	emit(" ", a[len(a)-end:]...)
	return out
}
