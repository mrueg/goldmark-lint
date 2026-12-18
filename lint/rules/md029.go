package rules

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/mrueg/goldmark-lint/lint"
	"github.com/yuin/goldmark/v2/ast"
)

// MD029 checks that ordered list items use a consistent numbering style.
type MD029 struct {
	// Style is the required style: "one_or_ordered" (default), "one", "ordered", or "zero".
	Style string `json:"style"`
}

func (r MD029) ID() string          { return "MD029" }
func (r MD029) Aliases() []string   { return []string{"ol-prefix"} }
func (r MD029) Description() string { return "Ordered list item prefix" }

// orderedItemRE matches an ordered list item prefix, capturing leading spaces,
// the number, and the separator character (. or )).
var orderedItemRE = regexp.MustCompile(`^( *)(\d+)([.)]) `)

// Fix rewrites ordered list item numbers to match the configured style.
func (r MD029) Fix(source []byte) []byte {
	style := r.Style
	if style == "" {
		style = "one_or_ordered"
	}

	lines := strings.Split(string(source), "\n")

	// listGroup tracks a contiguous sequence of ordered list items at the same indent level.
	type listGroup struct {
		indent  int
		indices []int // line indices
		numbers []int // original numbers
	}

	// applyGroup calculates expected numbers for a group and records fixes.
	applyGroup := func(g *listGroup, expected map[int]int) {
		if len(g.indices) == 0 {
			return
		}
		allOne := true
		sequential := true
		for i, n := range g.numbers {
			if n != 1 {
				allOne = false
			}
			if n != i+1 {
				sequential = false
			}
		}
		for i, lineIdx := range g.indices {
			var want int
			switch style {
			case "one":
				want = 1
			case "zero":
				want = 0
			case "ordered":
				want = i + 1
			case "one_or_ordered":
				if allOne || sequential {
					want = g.numbers[i] // already valid, no change
				} else {
					want = i + 1
				}
			}
			if want != g.numbers[i] {
				expected[lineIdx] = want
			}
		}
	}

	// Stack of active list groups at different indent levels.
	var stack []*listGroup
	expected := map[int]int{}

	for i, line := range lines {
		m := orderedItemRE.FindStringSubmatch(line)
		if m == nil {
			if strings.TrimSpace(line) == "" {
				continue // blank lines don't interrupt a list
			}
			// Non-blank, non-list line: if not indented, flush all groups.
			if strings.TrimLeft(line, " \t") == line {
				for _, g := range stack {
					applyGroup(g, expected)
				}
				stack = nil
			}
			continue
		}

		indent := len(m[1])
		num, _ := strconv.Atoi(m[2])

		// Pop groups with deeper indent (exiting sub-lists).
		for len(stack) > 0 && stack[len(stack)-1].indent > indent {
			g := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			applyGroup(g, expected)
		}

		// Reuse top group if same indent, else push a new one.
		if len(stack) > 0 && stack[len(stack)-1].indent == indent {
			g := stack[len(stack)-1]
			g.indices = append(g.indices, i)
			g.numbers = append(g.numbers, num)
		} else {
			stack = append(stack, &listGroup{
				indent:  indent,
				indices: []int{i},
				numbers: []int{num},
			})
		}
	}
	// Flush remaining groups.
	for _, g := range stack {
		applyGroup(g, expected)
	}

	// Apply fixes.
	for lineIdx, want := range expected {
		m := orderedItemRE.FindStringSubmatch(lines[lineIdx])
		if m == nil {
			continue
		}
		rest := lines[lineIdx][len(m[0]):]
		lines[lineIdx] = m[1] + strconv.Itoa(want) + m[3] + " " + rest
	}

	return []byte(strings.Join(lines, "\n"))
}

// listItemNumber returns the number of the ordered list marker at pos, or -1.
func listItemNumber(source []byte, pos int) int {
	end := pos
	for end < len(source) && source[end] >= '0' && source[end] <= '9' {
		end++
	}
	n, err := strconv.Atoi(string(source[pos:end]))
	if err != nil {
		return -1
	}
	return n
}

// lineIndent returns the number of leading space characters in line.
func lineIndent(line string) int {
	n := 0
	for n < len(line) && line[n] == ' ' {
		n++
	}
	return n
}

// gapKeepsListOpen reports whether the source lines strictly between two
// ordered-list fragments leave the earlier list open as far as markdownlint is
// concerned, so the later fragment continues its numbering rather than starting
// a new list.
//
// goldmark ends a list at a link reference definition written flush against the
// left margin, while micromark (which markdownlint uses) keeps the list open
// when the surrounding content is indented into it. Only that case is treated
// as a continuation: every non-blank line in the gap must be either a link
// reference definition or indented past the list markers, and at least one must
// be indented. A blockquote, fenced code block, thematic break, HTML block,
// heading or plain paragraph at the left margin genuinely terminates the list
// in both parsers, and the fragment after it must restart at 1.
//
// fromLine and toLine are 1-based and exclusive at both ends.
func gapKeepsListOpen(lines []string, fromLine, toLine, markerIndent int) bool {
	sawIndentedContent := false
	for i := fromLine; i < toLine-1; i++ {
		if i < 0 || i >= len(lines) {
			continue
		}
		line := lines[i]
		if strings.TrimSpace(line) == "" {
			continue
		}
		if lineIndent(line) > markerIndent {
			sawIndentedContent = true
			continue
		}
		if linkRefLabel(line) != "" {
			continue
		}
		return false
	}
	return sawIndentedContent
}

// Check validates ordered list item numbering style.
func (r MD029) Check(doc *lint.Document) []lint.Violation {
	style := r.Style
	if style == "" {
		style = "one_or_ordered"
	}

	var violations []lint.Violation

	// prevFragment records, per parent node, the trailing state of the most
	// recent valid consecutive ordered list, so that a following fragment can be
	// recognised as a continuation the parser split off. See gapKeepsListOpen.
	type fragment struct {
		lastNum      int
		count        int
		lastLine     int
		markerIndent int
	}
	prevFragment := map[ast.Node]fragment{}

	// Walk AST ordered lists and check each list independently.
	_ = ast.Walk(doc.AST, func(n ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}
		list, ok := n.(*ast.List)
		if !ok || !list.IsOrdered() {
			return ast.WalkContinue, nil
		}

		// Collect line numbers and prefix numbers for each list item.
		type item struct {
			line   int
			number int
		}
		var items []item

		for child := list.FirstChild(); child != nil; child = child.NextSibling() {
			li, ok2 := child.(*ast.ListItem)
			if !ok2 {
				continue
			}
			lineNum := doc.LineAt(li.Pos())
			num := listItemNumber(doc.Source, li.Pos())
			if lineNum <= 0 || num < 0 {
				// Cannot determine line or number; skip to avoid false positives.
				continue
			}
			items = append(items, item{lineNum, num})
		}

		if len(items) == 0 {
			return ast.WalkContinue, nil
		}

		// Determine what style is used in this list.
		allOne := true
		allZero := true
		for _, it := range items {
			if it.number != 1 {
				allOne = false
			}
			if it.number != 0 {
				allZero = false
			}
			if !allOne && !allZero {
				break
			}
		}
		// sequentialFrom1: items are 1, 2, 3, ... (used for "ordered" style).
		sequentialFrom1 := true
		for i, it := range items {
			if it.number != i+1 {
				sequentialFrom1 = false
				break
			}
		}
		// sequentialFromFirst: items form a consecutive sequence starting from
		// items[0], where the starting value is 0 or 1 (used for "one_or_ordered"
		// style; markdownlint treats 0-based and 1-based sequences as valid).
		sequentialFromFirst := items[0].number == 0 || items[0].number == 1
		for i, it := range items {
			if it.number != items[0].number+i {
				sequentialFromFirst = false
				break
			}
		}

		switch style {
		case "one":
			if !allOne {
				for _, it := range items {
					if it.number != 1 {
						violations = append(violations, lint.Violation{
							Rule:    r.ID(),
							Line:    it.line,
							Column:  1,
							Message: fmt.Sprintf("Ordered list item prefix [Expected: 1; Actual: %d]", it.number),
						})
					}
				}
			}
		case "zero":
			if !allZero {
				for _, it := range items {
					if it.number != 0 {
						violations = append(violations, lint.Violation{
							Rule:    r.ID(),
							Line:    it.line,
							Column:  1,
							Message: fmt.Sprintf("Ordered list item prefix [Expected: 0; Actual: %d]", it.number),
						})
					}
				}
			}
		case "ordered":
			if !sequentialFrom1 {
				for i, it := range items {
					expected := i + 1
					if it.number != expected {
						violations = append(violations, lint.Violation{
							Rule:    r.ID(),
							Line:    it.line,
							Column:  1,
							Message: fmt.Sprintf("Ordered list item prefix [Expected: %d; Actual: %d]", expected, it.number),
						})
					}
				}
			}
		case "one_or_ordered":
			// markerIndent is the indentation of this list's markers, used to
			// decide whether intervening lines are indented into the list.
			markerIndent := 0
			if items[0].line-1 >= 0 && items[0].line-1 < len(doc.Lines) {
				markerIndent = lineIndent(doc.Lines[items[0].line-1])
			}
			// Valid if all items are the same number, or items form a consecutive
			// sequence starting at 0 or 1.
			if allOne || sequentialFromFirst {
				if sequentialFromFirst && len(items) > 1 {
					prevFragment[list.Parent()] = fragment{
						lastNum:      items[len(items)-1].number,
						count:        len(items),
						lastLine:     items[len(items)-1].line,
						markerIndent: markerIndent,
					}
				}
				break
			}
			first := items[0].number
			if first > 1 {
				// A fragment the parser split off from a still-open list keeps
				// the earlier numbering; anything else must restart at 1.
				consecutive := true
				for i := 1; i < len(items); i++ {
					if items[i].number != items[i-1].number+1 {
						consecutive = false
						break
					}
				}
				if prev, ok := prevFragment[list.Parent()]; ok &&
					consecutive && len(items) > 1 && prev.count > 1 &&
					first == prev.lastNum+1 &&
					gapKeepsListOpen(doc.Lines, prev.lastLine, items[0].line, prev.markerIndent) {
					prevFragment[list.Parent()] = fragment{
						lastNum:      items[len(items)-1].number,
						count:        len(items),
						lastLine:     items[len(items)-1].line,
						markerIndent: markerIndent,
					}
					return ast.WalkContinue, nil
				}
				// A list whose first item is neither 0 nor 1 is a violation, and
				// the expected numbering restarts from 1. markdownlint applies
				// this to every list, including one that a block-level
				// interruption (blockquote, fenced code block, thematic break,
				// HTML block) has split off from an earlier list.
				for i, it := range items {
					expected := i + 1
					if it.number != expected {
						violations = append(violations, lint.Violation{
							Rule:    r.ID(),
							Line:    it.line,
							Column:  1,
							Message: fmt.Sprintf("Ordered list item prefix [Expected: %d; Actual: %d]", expected, it.number),
						})
					}
				}
			} else if len(items) >= 2 && items[1].number == first {
				// First two items are the same: "all same" style; flag deviations.
				for _, it := range items {
					if it.number != first {
						violations = append(violations, lint.Violation{
							Rule:    r.ID(),
							Line:    it.line,
							Column:  1,
							Message: fmt.Sprintf("Ordered list item prefix [Expected: %d; Actual: %d]", first, it.number),
						})
					}
				}
			} else {
				// Sequential from first (0 or 1) but items don't match: flag.
				for i, it := range items {
					expected := first + i
					if it.number != expected {
						violations = append(violations, lint.Violation{
							Rule:    r.ID(),
							Line:    it.line,
							Column:  1,
							Message: fmt.Sprintf("Ordered list item prefix [Expected: %d; Actual: %d]", expected, it.number),
						})
					}
				}
			}
		}

		return ast.WalkContinue, nil
	})

	return violations
}
