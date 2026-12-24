package commands

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/Utahjezz/mimir/pkg/indexer"
	"github.com/spf13/cobra"
)

var (
	contextFile      string
	contextLimit     int
	contextJSON      bool
	contextNoRefresh bool
)

var contextCmd = &cobra.Command{
	Use:   "context <root> <symbol>",
	Short: "Show a symbol's code with its callers and callees",
	Long: `Show what is needed to understand <symbol> in one call: its code, the methods of a
type, who calls it, with the line of the call, and what it calls, with the
signature of each.

<symbol> can be qualified, as in Type.Method. If several definitions share the
name, the first three are shown and the others listed; --file picks the one in
that file.

Calls are resolved as in the callers command. Those matched by name only are
marked [name-only] and may refer to something else. Callers are listed with
resolved calls first, and with tests after other code.`,
	Example: "  mimir context . Resolver.callersOf\n  mimir context . Run --file pkg/indexer/walk.go --limit 5",
	Args:    cobra.ExactArgs(2),
	RunE:    runContext,
}

func runContext(cmd *cobra.Command, args []string) error {
	root, symbol := args[0], args[1]
	if contextLimit < 0 {
		return fmt.Errorf("--limit must be >= 0 (got %d)", contextLimit)
	}

	db, err := indexer.OpenIndex(root)
	if err != nil {
		return fmt.Errorf("cannot open index: %w", err)
	}
	defer db.Close()

	if !contextNoRefresh {
		if _, err := indexer.AutoRefresh(root, db, RefreshThreshold); err != nil {
			return fmt.Errorf("auto-refresh: %w", err)
		}
	}

	var files []string
	if contextFile != "" {
		files = []string{filepath.ToSlash(filepath.Clean(contextFile))}
	}
	result, err := indexer.FindContext(root, db, symbol, contextLimit, files...)
	if err != nil {
		return err
	}
	if contextJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(result)
	}
	writeContext(cmd.OutOrStdout(), result)
	return nil
}

func writeContext(w io.Writer, result indexer.ContextResult) {
	for i, s := range result.Definitions {
		if i > 0 {
			fmt.Fprint(w, "\n---\n\n")
		}
		fmt.Fprintf(w, "%s %s  %s:%d-%d\n\n%s\n", s.Type, contextName(s.SymbolLocation), s.File, s.Line, s.EndLine, s.Code)
		if shown := strings.Count(s.Code, "\n") + 1; shown < s.CodeLines {
			fmt.Fprintf(w, "... %d more lines, use --limit 0 to show all\n", s.CodeLines-shown)
		}

		var methods, callers, callees []string
		for _, m := range s.Methods {
			methods = append(methods, fmt.Sprintf("%s:%d  %s", m.File, m.Line, m.Signature))
		}
		writeContextList(w, "Methods", methods, s.MethodsTotal)

		// In languages without resolution every match is by name: do not say so.
		resolved := false
		for _, c := range s.Callers {
			resolved = resolved || !c.NameOnly
		}
		for _, c := range s.Callers {
			name := contextName(indexer.SymbolLocation{Symbol: c.Symbol, Parent: c.Parent})
			line := fmt.Sprintf("%s:%d %s", c.File, c.Lines[0], name)
			if n := len(c.Lines) - 1; n > 0 {
				line += fmt.Sprintf(" (+%d calls)", n)
			}
			if c.NameOnly && resolved {
				line += " [name-only]"
			}
			callers = append(callers, line+"  "+c.Text)
		}
		writeContextList(w, "Callers", callers, s.CallersTotal)
		if s.CallersUnlikely > 0 {
			fmt.Fprintf(w, "  %d more call sites match only by name, in files that do not import it\n", s.CallersUnlikely)
		}

		for _, c := range s.Callees {
			line := fmt.Sprintf("%s:%d  %s", c.File, c.Line, c.Signature)
			if !strings.Contains(c.Signature, c.Parent) { // as Go receivers do
				line = fmt.Sprintf("%s:%d %s  %s", c.File, c.Line, contextName(c.SymbolLocation), c.Signature)
			}
			if c.Candidates > 1 {
				line = fmt.Sprintf("%s: one of %d definitions", c.Symbol, c.Candidates)
			}
			if c.NameOnly {
				line += " [name-only]"
			}
			callees = append(callees, line)
		}
		writeContextList(w, "Calls", callees, s.CalleesTotal)
		if len(s.External) > 0 {
			fmt.Fprintf(w, "\nCalls outside the index: %s\n", strings.Join(s.External, ", "))
		}
	}
	if len(result.Others) > 0 {
		fmt.Fprintf(w, "\n---\n\n%d more definitions, use --file or Type.Method to pick one:\n", len(result.Others))
		for _, o := range result.Others {
			fmt.Fprintf(w, "  %s:%d %s\n", o.File, o.Line, contextName(o))
		}
	}
}

func contextName(l indexer.SymbolLocation) string {
	if l.Parent == "" {
		return l.Symbol
	}
	return l.Parent + "." + l.Symbol
}

func writeContextList(w io.Writer, title string, lines []string, total int) {
	if total == 0 {
		return
	}
	fmt.Fprintf(w, "\n%s (%d):\n", title, total)
	for _, line := range lines {
		fmt.Fprintf(w, "  %s\n", line)
	}
	if n := total - len(lines); n > 0 {
		fmt.Fprintf(w, "  ... %d more, use --limit 0 to list all\n", n)
	}
}
