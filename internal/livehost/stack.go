package livehost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Input is one step to deliver.
type Input struct {
	Seq      string
	Source   string
	Position string
	Data     []byte
}

// Output is a row that appeared during a step.
type Output struct {
	Sink string
	Data []byte
}

const (
	kafkaPrefix      = "kafka:"
	kafkaBatchPrefix = "kafka-batch:"
	kafkaControl     = "kafka:control"
	errorLine        = "KAVACH_ERROR="
)

// rows counts the rows of each sink, in the order they were printed.
type rows struct {
	order []Output
	count map[string]int // sink + "\x00" + row
}

func rowKey(o Output) string { return o.Sink + "\x00" + string(o.Data) }

// Stack is a running stack, driven one step at a time.
type Stack struct {
	cfg  *Config
	seen rows
}

func NewStack(cfg *Config) *Stack { return &Stack{cfg: cfg} }

// Reset returns the stack to its starting state. An error means the stack
// cannot be used, never that the service misbehaved.
func (s *Stack) Reset(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()
	if _, err := s.run(ctx, "reset", s.cfg.Reset, nil); err != nil {
		return err
	}
	seen, err := s.settle(ctx)
	s.seen = seen
	return err
}

// Step delivers in, waits for the stack to settle and returns the rows that
// appeared. rejected is the service's own error for the input, if any; err
// means the step could not be carried out.
func (s *Stack) Step(ctx context.Context, in Input) (outs []Output, rejected string, err error) {
	ctx, cancel := context.WithTimeout(ctx, s.cfg.Timeout)
	defer cancel()

	command := s.command(in.Source)
	if command == "" {
		if in.Source == kafkaControl {
			return nil, "", nil // a running consumer handles its own rebalances
		}
		return nil, "", fmt.Errorf("no command under sources delivers %q", in.Source)
	}
	records, err := recordsOf(in)
	if err != nil {
		return nil, "", fmt.Errorf("input %s: %w", in.Seq, err)
	}
	out, err := s.run(ctx, "delivering "+in.Source, command, append(bytes.Join(records, []byte("\n")), '\n'),
		"KAVACH_SEQ="+in.Seq, "KAVACH_SOURCE="+in.Source, "KAVACH_POSITION="+in.Position,
		"KAVACH_RECORDS="+strconv.Itoa(len(records)))
	if err != nil {
		return nil, "", err
	}
	for _, line := range strings.Split(string(out), "\n") {
		if msg, ok := strings.CutPrefix(strings.TrimSpace(line), errorLine); ok {
			rejected = msg
		}
	}

	now, err := s.settle(ctx)
	if err != nil {
		return nil, "", err
	}
	before := maps.Clone(s.seen.count)
	for _, o := range now.order {
		if k := rowKey(o); before[k] > 0 {
			before[k]--
		} else {
			outs = append(outs, o)
		}
	}
	s.seen = now
	return outs, rejected, nil
}

// command finds the delivery command for source. A poll goes to the command
// for its topic's records unless it has one of its own.
func (s *Stack) command(source string) string {
	if c := s.cfg.Sources[source]; c != "" {
		return c
	}
	if topic, ok := strings.CutPrefix(source, kafkaBatchPrefix); ok {
		return s.cfg.Sources[kafkaPrefix+topic]
	}
	return ""
}

// recordsOf returns the records of in, one for anything but a poll, each on a
// single line.
func recordsOf(in Input) ([][]byte, error) {
	records := [][]byte{in.Data}
	if strings.HasPrefix(in.Source, kafkaBatchPrefix) {
		var poll []struct {
			Value []byte `json:"value_b64"`
		}
		if err := json.Unmarshal(in.Data, &poll); err != nil {
			return nil, fmt.Errorf("not a poll: %w", err)
		}
		records = records[:0]
		for _, r := range poll {
			records = append(records, r.Value)
		}
	}
	for i, r := range records {
		r = bytes.TrimRight(r, "\r\n")
		if bytes.ContainsAny(r, "\r\n") {
			var line bytes.Buffer
			if err := json.Compact(&line, r); err != nil {
				return nil, errors.New("a record spans several lines and is not JSON")
			}
			r = line.Bytes()
		}
		records[i] = r
	}
	return records, nil
}

// settle observes the stack until its rows stop changing.
func (s *Stack) settle(ctx context.Context) (rows, error) {
	last, err := s.observe(ctx)
	if err != nil {
		return rows{}, err
	}
	since := time.Now()
	poll := max(s.cfg.Settle/5, 10*time.Millisecond)
	for {
		select {
		case <-ctx.Done():
			return rows{}, fmt.Errorf("the stack's rows were still changing after %s; raise timeout", s.cfg.Timeout)
		case <-time.After(poll):
		}
		cur, err := s.observe(ctx)
		if err != nil {
			return rows{}, err
		}
		if !maps.Equal(cur.count, last.count) {
			last, since = cur, time.Now()
		} else if time.Since(since) >= s.cfg.Settle {
			return cur, nil
		}
	}
}

func (s *Stack) observe(ctx context.Context) (rows, error) {
	r := rows{count: map[string]int{}}
	for _, o := range s.cfg.Observe {
		out, err := s.run(ctx, "observing "+o.Sink, o.Command, nil)
		if err != nil {
			return rows{}, err
		}
		for _, line := range bytes.Split(out, []byte("\n")) {
			if line = bytes.TrimSpace(line); len(line) > 0 {
				row := Output{Sink: o.Sink, Data: line}
				r.order = append(r.order, row)
				r.count[rowKey(row)]++
			}
		}
	}
	return r, nil
}

// run executes a command of the configuration and returns its stdout.
func (s *Stack) run(ctx context.Context, what, command string, stdin []byte, env ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "sh", "-c", command)
	cmd.Dir = filepath.Dir(s.cfg.path)
	cmd.Env = append(os.Environ(), env...)
	cmd.Stdin = bytes.NewReader(stdin)
	cmd.WaitDelay = time.Second // a background child may keep the pipes open
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	switch {
	case err == nil, errors.Is(err, exec.ErrWaitDelay):
		return stdout.Bytes(), nil
	case ctx.Err() != nil:
		err = fmt.Errorf("not done after %s", s.cfg.Timeout)
	}
	msg := bytes.TrimSpace(stderr.Bytes())
	if len(msg) > 500 {
		msg = msg[len(msg)-500:]
	}
	return nil, fmt.Errorf("%s (%s): %w: %s", what, command, err, msg)
}
