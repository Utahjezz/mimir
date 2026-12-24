package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"slices"

	"github.com/Utahjezz/mimir/pkg/indexer"
	"github.com/spf13/cobra"
)

var (
	impactDiffBase      string
	impactDiffMaxDepth  int
	impactDiffLimit     int
	impactDiffJSON      bool
	impactDiffNoRefresh bool
)

func runImpactDiff(cmd *cobra.Command, args []string) error {
	if !cmd.Flags().Changed("diff") {
		if len(args) > 0 {
			return fmt.Errorf("--diff is required, as in: mimir impact %s --diff main", args[0])
		}
		return cmd.Help()
	}
	if impactDiffMaxDepth < 0 {
		return fmt.Errorf("--max-depth must be >= 0 (got %d)", impactDiffMaxDepth)
	}
	root := "."
	if len(args) > 0 {
		root = args[0]
	}

	if !impactDiffNoRefresh {
		db, err := indexer.OpenIndex(root)
		if err != nil {
			return fmt.Errorf("cannot open index: %w", err)
		}
		// Edits made a moment ago count too, so do not wait for RefreshThreshold.
		_, err = indexer.AutoRefresh(root, db, 0)
		db.Close()
		if err != nil {
			return fmt.Errorf("auto-refresh: %w", err)
		}
	}

	result, err := indexer.AnalyzeDiff(root, impactDiffBase, impactDiffMaxDepth)
	if err != nil {
		return err
	}
	if impactDiffJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}
	writeImpactDiff(cmd.OutOrStdout(), result, impactDiffLimit)
	return nil
}

func writeImpactDiff(w io.Writer, result indexer.DiffImpact, limit int) {
	fmt.Fprintf(w, "Changes since %s (merge base %.7s): %d symbols changed, %d callers affected, %d test files\n",
		result.Base, result.MergeBase, len(result.Changed), len(result.Affected), len(result.TestFiles))

	name := func(parent, symbol string) string {
		if parent == "" {
			return symbol
		}
		return parent + "." + symbol
	}

	var broken, brokenByName []string
	for _, s := range result.Changed {
		for _, c := range s.BrokenCallers {
			line := fmt.Sprintf("%s:%d uses %s, %s from %s", c.CallerFile, c.Line,
				name(s.Parent, s.Symbol), s.Change, previousFile(s))
			if c.NameOnly {
				brokenByName = append(brokenByName, line)
			} else {
				broken = append(broken, line)
			}
		}
	}
	writeSection(w, "Broken: calls to definitions that are gone", broken, limit)
	writeSection(w, "Possibly broken [name-only]", brokenByName, limit)

	var changed []string
	for _, s := range result.Changed {
		line := fmt.Sprintf("%-8s %s:%d %s", s.Change, s.File, s.Line, name(s.Parent, s.Symbol))
		if s.PreviousFile != "" {
			line += " (from " + s.PreviousFile + ")"
		}
		changed = append(changed, line)
	}
	writeSection(w, "Changed symbols", changed, limit)

	// In languages without resolution every match is by name: do not say so.
	resolved := slices.ContainsFunc(result.Affected, func(c indexer.DiffCaller) bool { return !c.NameOnly })
	byTitle := make(map[string][]string)
	var titles []string
	for _, nameOnly := range []bool{false, true} {
		for _, c := range result.Affected {
			if c.NameOnly != nameOnly {
				continue
			}
			title := fmt.Sprintf("Affected callers, depth %d", c.Depth)
			if nameOnly && resolved {
				title += " [name-only]"
			}
			if byTitle[title] == nil {
				titles = append(titles, title)
			}
			byTitle[title] = append(byTitle[title], fmt.Sprintf("%s:%d %s, via %s", c.File, c.Line, name(c.Parent, c.Symbol), c.Via))
		}
	}
	for _, title := range titles {
		writeSection(w, title, byTitle[title], limit)
	}

	var tests, testsByName []string
	for _, t := range result.TestFiles {
		if t.NameOnly && resolved {
			testsByName = append(testsByName, t.File)
		} else {
			tests = append(tests, t.File)
		}
	}
	writeSection(w, "Affected test files", tests, limit)
	writeSection(w, "Affected test files [name-only]", testsByName, limit)
	writeSection(w, "Changed only outside symbols, impact unknown", result.OutsideSymbols, limit)
	writeSection(w, "Warnings", result.Warnings, limit)
}

func previousFile(s indexer.DiffSymbol) string {
	if s.PreviousFile != "" {
		return s.PreviousFile
	}
	return s.File
}

// writeSection prints a titled list, cut to limit lines unless that is 0.
func writeSection(w io.Writer, title string, lines []string, limit int) {
	if len(lines) == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s (%d):\n", title, len(lines))
	for i, line := range lines {
		if limit > 0 && i == limit {
			fmt.Fprintf(w, "  ... %d more, use --limit 0 to list all\n", len(lines)-limit)
			return
		}
		fmt.Fprintf(w, "  %s\n", line)
	}
}
