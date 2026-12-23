package cmd

import (
	"io"
	"strings"

	"github.com/charmbracelet/lipgloss"
	"github.com/lucasb-eyer/go-colorful"

	"github.com/scttfrdmn/cargoship/internal/termsafe"
)

/*
	keyword = lipgloss.NewStyle().
		Foreground(lipgloss.Color("#04B575")).
		Bold(true).
		Render
	important = lipgloss.NewStyle().
			Foreground(lipgloss.Color("201")).
			Bold(true).
			Render
*/

var paragraph = lipgloss.NewStyle().
	Width(78).
	Padding(1, 0, 0, 2).
	Render

func makeGradientRamp(length int) []lipgloss.Color {
	const startColor = "#F967DC"
	const endColor = "#6B50FF"
	var (
		c        = make([]lipgloss.Color, length)
		start, _ = colorful.Hex(startColor)
		end, _   = colorful.Hex(endColor)
	)
	for i := 0; i < length; i++ {
		step := start.BlendLuv(end, float64(i)/float64(length))
		c[i] = lipgloss.Color(step.Hex())
	}
	return c
}

// styled is text in style, made terminal-safe first (termsafe.String,
// #2815), so a value a manifest or a listing names can't act on the
// terminal through it. A terminal-safe writer escapes a style's colors too,
// so a line that holds one is written to its termsafe.Raw.
func styled(style lipgloss.Style, text string) string {
	return style.Render(termsafe.String(text))
}

// rawStdout is termsafe.Stdout as the CLI writes its own escapes to it: a
// line that holds makeHeader's bold, a chart's colors or a progress line's
// \r, which the terminal-safe writer would escape too (#2815). Each value
// such a line holds is made terminal-safe first: makeHeader and styled make
// their text so, and termsafe.String any other.
func rawStdout() io.Writer { return termsafe.Raw(termsafe.Stdout()) }

// makeGradientText is str with each character in a color of the gradient,
// made terminal-safe first (styled).
func makeGradientText(baseStyle lipgloss.Style, str string) string {
	const minSize = 3
	runes := []rune(termsafe.String(str))
	if len(runes) < minSize {
		return string(runes)
	}
	b := strings.Builder{}
	for i, c := range makeGradientRamp(len(runes)) {
		b.WriteString(baseStyle.Foreground(c).Render(string(runes[i])))
	}
	return b.String()
}
