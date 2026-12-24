package commands

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Utahjezz/mimir/pkg/indexer"
	"github.com/spf13/cobra"
)

var (
	callersJSON      bool
	callersDepth     int
	callersNoRefresh bool
	callersAll       bool
	callersFile      string
)

var callersCmd = &cobra.Command{
	Use:   "callers <root> <symbol>",
	Short: "Show all call sites that invoke a symbol",
	Long: `Query the index for <root> and list every recorded call site that invokes
<symbol>. Results include the caller file, enclosing function, and line number.

<symbol> can be qualified, as in Type.Method. Go calls are resolved through
imports and types, JavaScript and TypeScript calls through imports. Calls that
cannot be resolved, such as those through interfaces or on JavaScript objects, are
matched by name and marked [name-only]. If several files define <symbol>, --file
picks the definition in one of them. When
<symbol> is one of several with that name, name-only matches in files that do not
import its package are only counted; --all lists them.

Use --depth N to recursively trace callers-of-callers up to N levels deep.
Default is --depth 2, which adds one level of context over the flat list.
--depth 1 gives the flat direct-callers list.
--depth 0 means unlimited depth — use with care on widely-called symbols.
Cycles are detected and marked with [cycle].`,
	Args: cobra.ExactArgs(2),
	RunE: runCallers,
}

func runCallers(cmd *cobra.Command, args []string) error {
	root, symbol := args[0], args[1]

	// Warn on unlimited depth before potentially emitting a very large result.
	if callersDepth == 0 && !callersJSON {
		fmt.Fprintln(cmd.ErrOrStderr(), "Warning: unlimited depth — output may be very large for widely-called symbols")
	}

	db, err := indexer.OpenIndex(root)
	if err != nil {
		return fmt.Errorf("cannot open index: %w", err)
	}
	defer db.Close()

	if !callersNoRefresh {
		if _, err := indexer.AutoRefresh(root, db, RefreshThreshold); err != nil {
			return fmt.Errorf("auto-refresh: %w", err)
		}
	}

	var files []string
	if callersFile != "" {
		files = []string{filepath.ToSlash(filepath.Clean(callersFile))}
	}

	if strings.Contains(symbol, ".") {
		defs, err := indexer.SearchSymbols(db, indexer.SearchQuery{Name: symbol, Limit: 1})
		if err != nil {
			return fmt.Errorf("callers query failed: %w", err)
		}
		if len(defs) == 0 {
			return fmt.Errorf("symbol %q not found in the index", symbol)
		}
	}

	if callersDepth == 1 {
		// Fast path: single level, preserve original behaviour.
		rows, err := indexer.FindCallers(db, symbol, files...)
		if err != nil {
			return fmt.Errorf("callers query failed: %w", err)
		}
		if !callersAll {
			total := len(rows)
			rows = slices.DeleteFunc(rows, func(r indexer.CallerRow) bool { return r.Unlikely })
			reportUnlikelyCallers(cmd, symbol, total-len(rows))
		}

		if callersJSON {
			return json.NewEncoder(cmd.OutOrStdout()).Encode(rows)
		}

		if len(rows) == 0 {
			fmt.Fprintf(cmd.OutOrStdout(), "no callers found for %q\n", symbol)
			return nil
		}

		exact := slices.ContainsFunc(rows, func(r indexer.CallerRow) bool { return !r.NameOnly })
		for _, r := range rows {
			caller := r.CallerName
			if caller == "" {
				caller = "<file scope>"
			}
			suffix := ""
			if exact && r.NameOnly {
				suffix = " [name-only]"
			}
			fmt.Fprintf(cmd.OutOrStdout(), "%-40s %-20s line %d%s\n",
				r.CallerFile, caller, r.Line, suffix)
		}
		return nil
	}

	// Recursive path.
	nodes, err := indexer.FindCallersRecursive(db, symbol, callersDepth, files...)
	if err != nil {
		return fmt.Errorf("callers query failed: %w", err)
	}
	if !callersAll {
		total := len(nodes)
		nodes = dropUnlikelyCallers(nodes)
		reportUnlikelyCallers(cmd, symbol, total-len(nodes))
	}

	if callersJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(nodes)
	}

	if len(nodes) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "no callers found for %q\n", symbol)
		return nil
	}

	printCallerTree(cmd, nodes, 0, hasExactCaller(nodes))
	return nil
}

func dropUnlikelyCallers(nodes []indexer.CallerNode) []indexer.CallerNode {
	nodes = slices.DeleteFunc(nodes, func(n indexer.CallerNode) bool { return n.Unlikely })
	for i := range nodes {
		nodes[i].Callers = dropUnlikelyCallers(nodes[i].Callers)
	}
	return nodes
}

func reportUnlikelyCallers(cmd *cobra.Command, symbol string, n int) {
	if n > 0 {
		fmt.Fprintf(cmd.ErrOrStderr(), "note: %d more call sites match only by name, in files that do not import %q; use --all to list them\n", n, symbol)
	}
}

func hasExactCaller(nodes []indexer.CallerNode) bool {
	return slices.ContainsFunc(nodes, func(n indexer.CallerNode) bool { return !n.NameOnly || hasExactCaller(n.Callers) })
}

// printCallerTree renders the recursive caller tree as an indented text tree.
// markNameOnly labels name-only matches; it is off when nothing was resolved,
// as in languages without resolution, where the label would be on every line.
func printCallerTree(cmd *cobra.Command, nodes []indexer.CallerNode, indent int, markNameOnly bool) {
	prefix := strings.Repeat("  ", indent)
	for _, n := range nodes {
		caller := n.CallerName
		if caller == "" {
			caller = "<file scope>"
		}
		suffix := ""
		if markNameOnly && n.NameOnly {
			suffix = " [name-only]"
		}
		if n.Cycle {
			suffix += " [cycle]"
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s%-40s %-20s line %d%s\n",
			prefix, n.CallerFile, caller, n.Line, suffix)
		if len(n.Callers) > 0 {
			printCallerTree(cmd, n.Callers, indent+1, markNameOnly)
		}
	}
}
