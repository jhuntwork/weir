package main

// Parsed is the internal representation passed to Execute.
type Parsed struct {
	Env     map[string]string
	Command string
	Args    []string
	Filters []Filter
	// MergeStderr sends stderr down the same pipe as stdout, as `2>&1` does, so
	// filters see one stream in the order the command wrote it.
	MergeStderr bool
	// Stdin is the text the command reads on standard input. Empty means none.
	Stdin string
}

// FilterType identifies which filter to apply.
type FilterType int

const (
	FilterGrep FilterType = iota
	FilterGrepV
	FilterJQ
	FilterHead
	FilterTail
	FilterSort
	FilterUniq
	FilterWC
	// FilterJQRaw is jq -r: strings print as their text, not as JSON.
	FilterJQRaw
)

// Filter is a single filter stage in the pipeline.
type Filter struct {
	Type FilterType
	Arg  string // pattern for grep, expression for jq, count for head/tail
}

// tokenize splits a command string into argv. It fails for anything that needs
// a shell; see splitCommand.
func tokenize(input string) ([]string, error) {
	argv, ref := splitCommand(input)
	if ref != nil {
		return nil, ref
	}
	return argv, nil
}
