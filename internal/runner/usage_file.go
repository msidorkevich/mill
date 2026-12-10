package runner

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/msidorkevich/mill/internal/budget"
)

// UsageFromCodexStream reads a codex raw stream file (codex exec --json) and returns the
// usage it reports, with the live handler's rules. codex reports no model and no cost, so
// model is always "" and finished always false: the caller estimates the cost from tokens.
func UsageFromCodexStream(path string) (u budget.Usage, model string, finished bool, err error) {
	s := &codexStream{}
	if err := eachStreamLine(path, func(line []byte) { s.Handle(line) }); err != nil {
		return budget.Usage{}, "", false, err
	}
	return s.Usage, "", false, nil
}

// UsageFromOpencodeStream reads an opencode raw stream file (opencode run --format json) and
// returns the usage it reports, with the live handler's rules. opencode reports no model, so
// model is always ""; finished is true when the stream reported a cost, so the cost needs no
// estimate.
func UsageFromOpencodeStream(path string) (u budget.Usage, model string, finished bool, err error) {
	s := &opencodeStream{}
	if err := eachStreamLine(path, func(line []byte) { s.Handle(line) }); err != nil {
		return budget.Usage{}, "", false, err
	}
	return s.Usage, "", s.CostReported, nil
}

// eachStreamLine calls handle with every non-blank line of the file at path.
func eachStreamLine(path string, handle func(line []byte)) error {
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("read agent stream: %w", err)
	}
	defer f.Close()
	r := bufio.NewReaderSize(f, 1<<20)
	for {
		line, rerr := r.ReadBytes('\n')
		if len(strings.TrimSpace(string(line))) > 0 {
			handle(line)
		}
		if rerr == io.EOF {
			return nil
		}
		if rerr != nil {
			return fmt.Errorf("read agent stream %s: %w", path, rerr)
		}
	}
}
