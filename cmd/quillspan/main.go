package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"

	"quillspan/internal/archive"
)

const (
	exitFailure    = 1
	exitUsage      = 2
	exitIncomplete = 3
	exitDifferent  = 4
)

type application struct {
	in     io.Reader
	out    io.Writer
	report io.Writer
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	app := application{in: os.Stdin, out: os.Stdout, report: os.Stderr}
	os.Exit(app.run(ctx, os.Args[1:]))
}

type operation func(context.Context, []string) (int, error)

func (a application) run(ctx context.Context, args []string) int {
	if len(args) == 0 {
		a.help(a.report)
		return exitUsage
	}
	commands := map[string]operation{
		"seal":            a.seal,
		"info":            a.info,
		"query":           a.query,
		"export":          a.export,
		"verify":          a.verify,
		"segment":         a.segment,
		"repack":          a.repack,
		"compare":         a.compare,
		"measure":         a.measure,
		"envelope":        a.envelope,
		"envelope-merge":  a.envelopeMerge,
		"merge":           a.envelopeMerge,
		"merge-envelope":  a.envelopeMerge,
		"merge-envelopes": a.envelopeMerge,
		"envelopes-merge": a.envelopeMerge,
		"nearest":         a.nearest,
		"session":         a.session,
		"fingerprint":     a.fingerprint,
		"cadence":         a.cadence,
	}
	if args[0] == "help" || args[0] == "--help" || args[0] == "-h" {
		a.help(a.out)
		return 0
	}
	operate, ok := commands[args[0]]
	if !ok {
		fmt.Fprintf(a.report, "quillspan: unknown command %q\n", args[0])
		a.help(a.report)
		return exitUsage
	}
	status, err := operate(ctx, args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return 0
	}
	if err != nil {
		fmt.Fprintf(a.report, "quillspan %s: %v\n", args[0], err)
		if status == 0 {
			if errors.Is(err, archive.ErrIncomplete) {
				return exitIncomplete
			}
			return exitFailure
		}
	}
	return status
}

func (a application) help(w io.Writer) {
	fmt.Fprintln(w, `Usage: quillspan COMMAND [flags] FILE...
Commands:
  seal      Import clock and sample CSV into an immutable archive
  info      Show the clock catalog and directory discovered at open
  query     Read an inclusive window and emit JSON Lines with positions
  export    Write a window in re-importable sample CSV
  verify    Physically read the data and cross-check its directory
  segment   Inspect a segment or a single sample at a physical address
  repack    Reseal verified physical samples into a new archive
  compare   Compare original sample representations by clock name and ordinal
  measure   Cross-check an indexed window against a full physical traversal
  envelope  Compute samples and exact numeric extrema within time buckets
  envelope-merge  Merge envelope JSON reports from adjacent fixed-origin windows and audit overlap/gaps
  nearest   Find before and after samples around a shared instant
  session   Reuse one open archive for JSON Lines window requests
  fingerprint  Hash each clock's complete selected sample stream
  cadence   Report observed gaps, repeated times and skipped ordinals
Use quillspan COMMAND -h for flags. Times are signed integer nanoseconds.`)
}

func (a application) flags(name, usage string) *flag.FlagSet {
	f := flag.NewFlagSet(name, flag.ContinueOnError)
	f.SetOutput(a.report)
	f.Usage = func() {
		fmt.Fprintf(a.report, "Usage: quillspan %s %s\n", name, usage)
		f.PrintDefaults()
	}
	return f
}

func parse(f *flag.FlagSet, args []string, count int) error {
	if err := f.Parse(args); err != nil {
		return err
	}
	if f.NArg() != count {
		return fmt.Errorf("expected %d positional arguments, got %d", count, f.NArg())
	}
	return nil
}

func writeJSON(w io.Writer, value any) error {
	encoder := json.NewEncoder(w)
	encoder.SetEscapeHTML(false)
	return encoder.Encode(value)
}

func status(complete bool) int {
	if complete {
		return 0
	}
	return exitIncomplete
}
