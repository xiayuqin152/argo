// Command registration for friendly CLI errors: the native module subcommands,
// spelling aliases and the edit-distance suggestion helper live next to the
// Route table so one test guards both the capability classification and the
// aliases. This package has no desktop or third-party CLI dependency.
package argocli

import "sort"

// NativeSubcommands maps each native command group (and the two-level
// "task race") to its canonical subcommands. Internal underscore-prefixed
// dispatch verbs are deliberately absent: they must never be suggested or
// documented as user-facing spelling.
var NativeSubcommands = map[string][]string{
	"worktree":  {"list", "check", "remove", "prune", "external", "scan-root", "show", "hide", "adopt", "release", "setup"},
	"task":      {"start", "send", "events", "inbox", "ack", "answer", "check", "wait", "result", "status", "compare-reports", "diff", "read", "list", "tree", "du", "board", "preflight", "review", "merge", "worktree", "race", "stop", "reparent"},
	"task race": {"start", "status", "pick"},
	"ledger":    {"list", "set", "split"},
	"slot":      {"run", "list"},
}

// CommandAlias documents one accepted spelling that resolves to a canonical
// subcommand. Capability is the effect class of the canonical command, so an
// alias can never widen what an Agent is allowed to do: an alias that deletes
// stays Destructive even if its name sounds harmless.
type CommandAlias struct {
	Group     string
	Alias     string
	Canonical string
	// Capability mirrors NativeCapabilities[Group][Canonical]; TestAlias
	// Capabilities fails if the two ever disagree, so an alias cannot quietly
	// change the effect class of the command it dispatches.
	Capability Capability
}

// NativeCapabilities classifies every native module subcommand the same way
// JSONRoutes classifies HTTP routes. The CLI still enforces its own validation
// locally; this table is the contract that aliases and the agent-context
// schema are checked against.
var NativeCapabilities = map[string]map[string]Capability{
	"worktree": {
		"list": Read, "check": Read, "external": Read, "scan-root": WriteGlobal, "show": WriteGlobal,
		"hide": WriteGlobal, "adopt": WriteGlobal, "release": WriteGlobal, "setup": WriteGlobal,
		"remove": Destructive, "prune": Destructive,
	},
	"task": {
		"events": Read, "wait": Read, "result": Read, "status": Read, "diff": Read,
		"compare-reports": Read, "du": Read,
		"read": Read, "list": Read, "tree": Read, "inbox": Read, "board": Read, "preflight": Read, "review": Read,
		"send": WriteOwnWS, "ack": WriteOwnWS, "answer": WriteOwnWS, "check": WriteOwnWS, "stop": WriteOwnWS, "reparent": WriteOwnWS,
		"start": WriteGlobal, "merge": WriteGlobal,
		"worktree": Destructive, "race": WriteGlobal,
	},
	"task race": {"status": Read, "start": WriteGlobal, "pick": Destructive},
	"ledger":    {"list": Read, "set": WriteOwnWS, "split": WriteOwnWS},
	"slot":      {"list": Read, "run": WriteGlobal},
}

// commandAliases is the single alias registry. Parsers resolve through
// LookupAlias before dispatching, and the agent-context schema exposes the same
// table, so there is no second alias list to drift from.
var commandAliases = []CommandAlias{
	{"worktree", "rm", "remove", NativeCapabilities["worktree"]["remove"]},
	{"worktree", "delete", "remove", NativeCapabilities["worktree"]["remove"]},
	{"task", "run", "start", NativeCapabilities["task"]["start"]},
	{"task", "ls", "list", NativeCapabilities["task"]["list"]},
	{"ledger", "ls", "list", NativeCapabilities["ledger"]["list"]},
	{"slot", "ls", "list", NativeCapabilities["slot"]["list"]},
}

// CommandAliases returns a copy of the alias registry.
func CommandAliases() []CommandAlias {
	out := make([]CommandAlias, len(commandAliases))
	copy(out, commandAliases)
	return out
}

// LookupAlias resolves one typed subcommand inside a group.
func LookupAlias(group, typed string) (CommandAlias, bool) {
	for _, a := range commandAliases {
		if a.Group == group && a.Alias == typed {
			return a, true
		}
	}
	return CommandAlias{}, false
}

// Suggest returns the closest known command to typed using the Levenshtein
// edit distance, or "" when nothing is close enough to be a credible hint.
// Only the registry is consulted: a suggestion is never executed. The threshold
// tolerates one or two fat-finger edits while rejecting unrelated words.
func Suggest(typed string, known []string) string {
	if typed == "" {
		return ""
	}
	runeLen := len([]rune(typed))
	limit := 1
	if runeLen > 4 {
		limit = 2
		if n := runeLen / 3; n > limit {
			limit = n
		}
	}
	best, bestDist := "", limit+1
	for _, candidate := range known {
		d := damerauLevenshtein(typed, candidate)
		if d < bestDist || d == bestDist && candidate < best {
			best, bestDist = candidate, d
		}
	}
	return best
}

// SortedSubcommands returns one group's canonical subcommands plus its aliases,
// sorted, for building suggestion candidate lists.
func SortedSubcommands(group string) []string {
	seen := map[string]bool{}
	for _, name := range NativeSubcommands[group] {
		seen[name] = true
	}
	for _, a := range commandAliases {
		if a.Group == group {
			seen[a.Alias] = true
		}
	}
	out := make([]string, 0, len(seen))
	for name := range seen {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// damerauLevenshtein computes optimal string alignment edit distance (counting
// single-character insertions, deletions, substitutions, and adjacent transpositions).
func damerauLevenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev2 := make([]int, len(rb)+1)
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			d := min3(curr[j-1]+1, prev[j]+1, prev[j-1]+cost)
			if i > 1 && j > 1 && ra[i-1] == rb[j-2] && ra[i-2] == rb[j-1] {
				if tr := prev2[j-2] + 1; tr < d {
					d = tr
				}
			}
			curr[j] = d
		}
		prev2, prev, curr = prev, curr, prev2
	}
	return prev[len(rb)]
}

func min3(a, b, c int) int {
	m := a
	if b < m {
		m = b
	}
	if c < m {
		m = c
	}
	return m
}
