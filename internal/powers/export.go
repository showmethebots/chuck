package powers

// What the warden (#200) shares with this check: which files are kernel,
// a patch's lines, and the charter's block.

// IsKernel says whether path is a kernel file under charter c; with no
// charter (nil), only the paths that are kernel in every repo.
func IsKernel(c *Charter, path string) bool { return isKernel(c, path) }

// PatchLine is one line of a patch: Op is '+', '-' or ' ', and Num its
// line in the PR's version (0 for a removed line).
type PatchLine struct {
	Op   byte
	Text string
	Num  int
}

// PatchLines are a patch's lines, hunk headers left out.
func PatchLines(patch string) []PatchLine {
	ls := patchLines(patch)
	out := make([]PatchLine, len(ls))
	for i, l := range ls {
		out[i] = PatchLine{Op: l.op, Text: l.text, Num: l.num}
	}
	return out
}
