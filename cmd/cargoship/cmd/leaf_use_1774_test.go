package cmd

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
)

// useArgCounts returns the fewest and most positional arguments c's Use line
// says it takes. The words of a [bracketed] group are optional, together; a
// "..." lets the word before it repeat; a --flag, and the VALUE after it,
// aren't arguments; any other word is a required one. most is -1 for no
// limit.
func useArgCounts(c *cobra.Command) (fewest, most int) {
	depth, flagValue := 0, false
	for _, w := range strings.Fields(c.Use)[1:] {
		// Only a bracket at a word's ends groups: <s3://bucket[/prefix]> is
		// one required word.
		opens, closes := len(w)-len(strings.TrimLeft(w, "[")), len(w)-len(strings.TrimRight(w, "]"))
		word := strings.Trim(w, "[]")
		switch {
		case word == "flags":
		case strings.HasPrefix(word, "-"):
			flagValue = !strings.Contains(word, "=")
		case flagValue:
			flagValue = false
		case word == "...", strings.HasSuffix(word, "..."):
			most = -1
			if word != "..." && depth+opens == 0 {
				fewest++
			}
		case word != "":
			if depth+opens == 0 {
				fewest++
			}
			if most >= 0 {
				most++
			}
		}
		depth += opens - closes
	}
	return fewest, most
}

// argsCounts returns the fewest and most of 0 to 4 arguments c's Args takes,
// -1 for most when it takes 4 (no limit, as far as a Use line can say).
func argsCounts(c *cobra.Command) (fewest, most int) {
	fewest, most = -1, -2
	for n := 0; n <= 4; n++ {
		args := make([]string, n)
		for i := range args {
			args[i] = fmt.Sprintf("s3://b/p/uploads/20261201-a1b2c3d%d", i)
		}
		if c.ValidateArgs(args) != nil {
			continue
		}
		if fewest < 0 {
			fewest = n
		}
		most = n
	}
	if most == 4 {
		most = -1
	}
	return fewest, most
}

// TestLeafUse_AgreesWithArgs pins the #1774 review: a leaf command's Use line
// said what it took, and its Args took something else. estimate [path] and
// alerts configure|enable|disable [channel] required their argument, and
// download S3_URL OUTPUT_DIR took the URL alone. The help and the generated
// reference are made from Use.
func TestLeafUse_AgreesWithArgs(t *testing.T) {
	root := NewRootCmd(&bytes.Buffer{})
	var walk func(c *cobra.Command)
	walk = func(c *cobra.Command) {
		if c.HasSubCommands() {
			for _, sub := range c.Commands() {
				walk(sub)
			}
			return
		}
		if c.Hidden || !c.Runnable() || c.Name() == "help" || c.Name() == "completion" {
			return
		}
		useFewest, useMost := useArgCounts(c)
		argsFewest, argsMost := argsCounts(c)
		if useFewest != argsFewest || useMost != argsMost {
			t.Errorf("%s: Use %q says %s, Args takes %s", c.CommandPath(), c.Use,
				countRange(useFewest, useMost), countRange(argsFewest, argsMost))
		}
	}
	walk(root)
}

// countRange is "1", "1 or 2", "1 or more".
func countRange(fewest, most int) string {
	switch {
	case most < 0:
		return fmt.Sprintf("%d or more", fewest)
	case fewest == most:
		return fmt.Sprint(fewest)
	}
	return fmt.Sprintf("%d to %d", fewest, most)
}
