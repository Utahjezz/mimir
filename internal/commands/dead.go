package commands

import (
	"encoding/json"
	"fmt"

	"github.com/Utahjezz/mimir/pkg/indexer"
	"github.com/spf13/cobra"
)

var (
	deadType       string
	deadFile       string
	deadUnexported bool
	deadJSON       bool
	deadNoRefresh  bool
)

var deadCmd = &cobra.Command{
	Use:   "dead <root>",
	Short: "Find symbols that are never called anywhere in the index",
	Long: `Scan the index for <root> and list functions/methods that have no recorded
callers in the refs table. Use --unexported to limit results to unexported
symbols and reduce false positives from public APIs.

NOTE: Go calls are resolved through imports and types, JavaScript and TypeScript
ones through imports. Calls that cannot be resolved, such as those through
interfaces or on JavaScript objects, and all calls in other languages, keep every
symbol with that name "live", so common names (e.g. Open, Close, Error) may be
missing from the results. Use --unexported and --file to narrow scope and reduce
noise.`,
	Args: cobra.ExactArgs(1),
	RunE: runDead,
}

func runDead(cmd *cobra.Command, args []string) error {
	root := args[0]

	db, err := indexer.OpenIndex(root)
	if err != nil {
		return fmt.Errorf("cannot open index: %w", err)
	}
	defer db.Close()

	if !deadNoRefresh {
		if _, err := indexer.AutoRefresh(root, db, RefreshThreshold); err != nil {
			return fmt.Errorf("auto-refresh: %w", err)
		}
	}

	q := indexer.DeadCodeQuery{
		Type:           deadType,
		FilePath:       deadFile,
		UnexportedOnly: deadUnexported,
	}

	symbols, err := indexer.FindDeadSymbols(db, q)
	if err != nil {
		return fmt.Errorf("dead code query failed: %w", err)
	}

	if deadJSON {
		return json.NewEncoder(cmd.OutOrStdout()).Encode(symbols)
	}

	if len(symbols) == 0 {
		checked, err := indexer.CountDeadCandidates(db, q)
		if err != nil {
			checked = 0
		}
		fmt.Fprintf(cmd.OutOrStdout(), "checked %d symbols — none unreachable\n", checked)
	} else {
		for _, s := range symbols {
			fmt.Fprintf(cmd.OutOrStdout(), "%-12s %-40s %s line %d\n",
				s.Type, s.Name, s.FilePath, s.Line)
		}
	}

	if !deadJSON {
		fmt.Fprintln(cmd.ErrOrStderr(), "warning: calls that could not be resolved are matched by name only — symbols whose names collide with"+
			" common stdlib names (e.g. Open, Close, Error, Read, Write, String) may be missing from results (false negatives)."+
			" Use --unexported and --file to reduce noise.")
	}

	return nil
}
