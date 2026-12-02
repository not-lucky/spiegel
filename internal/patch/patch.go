// Package patch implements a strict unified diff parser, atomic hunk applier,
// and unified diff generator for POST /patch, --mode stage, and trash diff.
package patch

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// FilePatch represents all hunks targeting a single file in a unified diff.
type FilePatch struct {
	OldPath string // "/dev/null" for newly created files
	NewPath string // "/dev/null" for deleted files
	Hunks   []Hunk
}

// IsCreate returns true if this FilePatch creates a new file.
func (fp FilePatch) IsCreate() bool { return fp.OldPath == "/dev/null" }

// IsDelete returns true if this FilePatch deletes an existing file.
func (fp FilePatch) IsDelete() bool { return fp.NewPath == "/dev/null" }

// TargetPath returns the canonical relative path affected by this FilePatch.
func (fp FilePatch) TargetPath() string {
	if fp.IsDelete() {
		return fp.OldPath
	}
	return fp.NewPath
}

// Hunk represents one @@ -oldStart,oldCount +newStart,newCount @@ block.
type Hunk struct {
	OldStart int
	OldCount int
	NewStart int
	NewCount int
	Lines    []HunkLine
}

// HunkLine represents one context (' '), removal ('-'), or addition ('+') line.
type HunkLine struct {
	Kind byte // ' ', '-', '+'
	Text string
	NoNL bool // true if followed by "\ No newline at end of file"
}

// Parse parses a unified diff into FilePatch entries.
func Parse(diffText string) ([]FilePatch, error) {
	rawLines := strings.Split(strings.ReplaceAll(diffText, "\r\n", "\n"), "\n")
	var patches []FilePatch
	i := 0
	for i < len(rawLines) {
		line := rawLines[i]
		if !strings.HasPrefix(line, "--- ") {
			i++
			continue
		}
		oldPath := parseHeaderPath(strings.TrimPrefix(line, "--- "))
		i++
		if i >= len(rawLines) || !strings.HasPrefix(rawLines[i], "+++ ") {
			return nil, fmt.Errorf("missing +++ header after --- %s", oldPath)
		}
		newPath := parseHeaderPath(strings.TrimPrefix(rawLines[i], "+++ "))
		i++

		fp := FilePatch{OldPath: oldPath, NewPath: newPath}
		for i < len(rawLines) {
			if strings.HasPrefix(rawLines[i], "diff --git ") || strings.HasPrefix(rawLines[i], "--- ") {
				break
			}
			if !strings.HasPrefix(rawLines[i], "@@ ") {
				i++
				continue
			}
			h, err := parseHunkHeader(rawLines[i])
			if err != nil {
				return nil, fmt.Errorf("file %s: %w", fp.TargetPath(), err)
			}
			i++
			oldRem, newRem := h.OldCount, h.NewCount
			for i < len(rawLines) && (oldRem > 0 || newRem > 0) {
				hl := rawLines[i]
				if strings.HasPrefix(hl, `\ No newline at end of file`) {
					if len(h.Lines) > 0 {
						h.Lines[len(h.Lines)-1].NoNL = true
					}
					i++
					continue
				}
				if hl == "" {
					// Empty context line (some diff producers omit trailing space on empty lines)
					if oldRem > 0 && newRem > 0 {
						h.Lines = append(h.Lines, HunkLine{Kind: ' ', Text: ""})
						oldRem--
						newRem--
						i++
						continue
					}
					break
				}
				kind := hl[0]
				text := hl[1:]
				switch kind {
				case ' ':
					h.Lines = append(h.Lines, HunkLine{Kind: ' ', Text: text})
					oldRem--
					newRem--
				case '-':
					h.Lines = append(h.Lines, HunkLine{Kind: '-', Text: text})
					oldRem--
				case '+':
					h.Lines = append(h.Lines, HunkLine{Kind: '+', Text: text})
					newRem--
				default:
					return nil, fmt.Errorf("file %s: unexpected hunk line prefix %q", fp.TargetPath(), kind)
				}
				i++
			}
			// Check trailing "\ No newline at end of file" right after the last line of the hunk.
			if i < len(rawLines) && strings.HasPrefix(rawLines[i], `\ No newline at end of file`) {
				if len(h.Lines) > 0 {
					h.Lines[len(h.Lines)-1].NoNL = true
				}
				i++
			}
			if oldRem != 0 || newRem != 0 {
				return nil, fmt.Errorf("file %s: truncated hunk (remaining old=%d new=%d)", fp.TargetPath(), oldRem, newRem)
			}
			fp.Hunks = append(fp.Hunks, h)
		}
		if len(fp.Hunks) == 0 && !fp.IsCreate() && !fp.IsDelete() {
			return nil, fmt.Errorf("file %s: patch contains no hunks", fp.TargetPath())
		}
		patches = append(patches, fp)
	}
	if len(patches) == 0 {
		return nil, errors.New("empty or invalid unified diff")
	}
	return patches, nil
}

func parseHeaderPath(s string) string {
	// Strip optional tab timestamp (e.g. "a/foo.go\t2026-12-02 ...")
	if tab := strings.IndexByte(s, '\t'); tab >= 0 {
		s = s[:tab]
	}
	s = strings.TrimSpace(s)
	if s == "/dev/null" {
		return s
	}
	if strings.HasPrefix(s, "a/") || strings.HasPrefix(s, "b/") {
		s = s[2:]
	}
	return s
}

func parseHunkHeader(line string) (Hunk, error) {
	// Format: @@ -oldStart[,oldCount] +newStart[,newCount] @@ [optional context]
	end := strings.Index(line[3:], " @@")
	if end < 0 {
		return Hunk{}, fmt.Errorf("malformed hunk header %q", line)
	}
	spec := strings.TrimSpace(line[3 : 3+end])
	fields := strings.Fields(spec)
	if len(fields) < 2 || !strings.HasPrefix(fields[0], "-") || !strings.HasPrefix(fields[1], "+") {
		return Hunk{}, fmt.Errorf("malformed hunk header %q", line)
	}
	os, oc, err := parseRange(fields[0][1:])
	if err != nil {
		return Hunk{}, err
	}
	ns, nc, err := parseRange(fields[1][1:])
	if err != nil {
		return Hunk{}, err
	}
	return Hunk{OldStart: os, OldCount: oc, NewStart: ns, NewCount: nc}, nil
}

func parseRange(s string) (int, int, error) {
	if comma := strings.IndexByte(s, ','); comma >= 0 {
		start, err1 := strconv.Atoi(s[:comma])
		count, err2 := strconv.Atoi(s[comma+1:])
		if err1 != nil || err2 != nil || start < 0 || count < 0 {
			return 0, 0, fmt.Errorf("invalid hunk range %q", s)
		}
		return start, count, nil
	}
	start, err := strconv.Atoi(s)
	if err != nil || start < 0 {
		return 0, 0, fmt.Errorf("invalid hunk range %q", s)
	}
	return start, 1, nil
}

// Apply applies fp strictly to original bytes and returns the resulting file bytes.
func Apply(original []byte, fp FilePatch) ([]byte, error) {
	if fp.IsCreate() {
		var out []string
		noTrailingNL := false
		for _, h := range fp.Hunks {
			for _, l := range h.Lines {
				if l.Kind != '+' {
					return nil, fmt.Errorf("create patch for %s contains non-addition line", fp.NewPath)
				}
				out = append(out, l.Text)
				noTrailingNL = l.NoNL
			}
		}
		if len(out) == 0 {
			return nil, nil
		}
		res := strings.Join(out, "\n")
		if !noTrailingNL {
			res += "\n"
		}
		return []byte(res), nil
	}

	hasTrailingNL := len(original) > 0 && original[len(original)-1] == '\n'
	var srcLines []string
	if len(original) > 0 {
		s := string(original)
		if hasTrailingNL {
			s = s[:len(s)-1]
		}
		srcLines = strings.Split(s, "\n")
	}

	var result []string
	srcIdx := 0
	outHasTrailingNL := hasTrailingNL

	for hi, h := range fp.Hunks {
		targetIdx := max(h.OldStart-1, 0)
		if targetIdx < srcIdx || targetIdx > len(srcLines) {
			return nil, fmt.Errorf("hunk %d out of range (start=%d, file lines=%d)", hi+1, h.OldStart, len(srcLines))
		}
		// Copy unchanged lines before hunk.
		result = append(result, srcLines[srcIdx:targetIdx]...)
		srcIdx = targetIdx

		for _, l := range h.Lines {
			switch l.Kind {
			case ' ':
				if srcIdx >= len(srcLines) || srcLines[srcIdx] != l.Text {
					return nil, fmt.Errorf("hunk %d context mismatch at line %d", hi+1, srcIdx+1)
				}
				result = append(result, srcLines[srcIdx])
				srcIdx++
				if srcIdx == len(srcLines) {
					outHasTrailingNL = !l.NoNL
				}
			case '-':
				if srcIdx >= len(srcLines) || srcLines[srcIdx] != l.Text {
					return nil, fmt.Errorf("hunk %d deletion mismatch at line %d", hi+1, srcIdx+1)
				}
				srcIdx++
			case '+':
				result = append(result, l.Text)
				outHasTrailingNL = !l.NoNL
			}
		}
	}

	if srcIdx < len(srcLines) {
		result = append(result, srcLines[srcIdx:]...)
		outHasTrailingNL = hasTrailingNL
	}

	if len(result) == 0 {
		return nil, nil
	}
	joined := strings.Join(result, "\n")
	if outHasTrailingNL {
		joined += "\n"
	}
	return []byte(joined), nil
}

// GenerateUnifiedDiff produces a compact unified diff between oldContent and newContent.
func GenerateUnifiedDiff(oldName, newName string, oldContent, newContent []byte) string {
	a := splitLines(oldContent)
	b := splitLines(newContent)

	// Simple LCS-based diff for clean unified output on moderate text files.
	if len(a)*len(b) > 4_000_000 {
		return fmt.Sprintf("--- %s\n+++ %s\n@@ -1,%d +1,%d @@\n (diff omitted: file too large for inline LCS)\n", oldName, newName, len(a), len(b))
	}

	type edit struct {
		kind byte
		text string
	}
	// Compute LCS table
	m, n := len(a), len(b)
	dp := make([][]int, m+1)
	for i := range m + 1 {
		dp[i] = make([]int, n+1)
	}
	for i := m - 1; i >= 0; i-- {
		for j := n - 1; j >= 0; j-- {
			if a[i] == b[j] {
				dp[i][j] = dp[i+1][j+1] + 1
			} else if dp[i+1][j] >= dp[i][j+1] {
				dp[i][j] = dp[i+1][j]
			} else {
				dp[i][j] = dp[i][j+1]
			}
		}
	}

	var edits []edit
	i, j := 0, 0
	for i < m && j < n {
		if a[i] == b[j] {
			edits = append(edits, edit{' ', a[i]})
			i++
			j++
		} else if dp[i+1][j] >= dp[i][j+1] {
			edits = append(edits, edit{'-', a[i]})
			i++
		} else {
			edits = append(edits, edit{'+', b[j]})
			j++
		}
	}
	for i < m {
		edits = append(edits, edit{'-', a[i]})
		i++
	}
	for j < n {
		edits = append(edits, edit{'+', b[j]})
		j++
	}

	hasChanges := false
	for _, e := range edits {
		if e.kind != ' ' {
			hasChanges = true
			break
		}
	}
	if !hasChanges {
		return ""
	}

	var sb strings.Builder
	fmt.Fprintf(&sb, "--- %s\n+++ %s\n", oldName, newName)
	oldStart := 1
	if m == 0 {
		oldStart = 0
	}
	newStart := 1
	if n == 0 {
		newStart = 0
	}
	fmt.Fprintf(&sb, "@@ -%d,%d +%d,%d @@\n", oldStart, m, newStart, n)
	for _, e := range edits {
		sb.WriteByte(e.kind)
		sb.WriteString(e.text)
		sb.WriteByte('\n')
	}
	return sb.String()
}

func splitLines(b []byte) []string {
	if len(b) == 0 {
		return nil
	}
	s := strings.TrimSuffix(string(b), "\n")
	return strings.Split(s, "\n")
}
