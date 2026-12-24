/*
Copyright © 2022-2026 SUSE LLC
SPDX-License-Identifier: Apache-2.0

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package runner

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"

	"github.com/suse/elemental/v3/pkg/log"
)

type run struct {
	logger log.Logger
}

type RunOption func(r *run)

func WithLogger(l log.Logger) RunOption {
	return func(r *run) {
		r.logger = l
	}
}

func NewRunner(opts ...RunOption) *run { //nolint:revive
	r := &run{}
	for _, o := range opts {
		o(r)
	}
	return r
}

func (r run) Run(command string, args ...string) ([]byte, error) {
	return r.RunEnv(command, []string{}, args...)
}

func (r run) RunEnv(command string, env []string, args ...string) ([]byte, error) {
	displayEnv := ""
	if len(env) > 0 {
		displayEnv = strings.Join(env, " ") + " "
	}
	r.debug("Running cmd: '%s %s %s'", displayEnv, command, strings.Join(args, " "))
	cmd := exec.Command(command, args...)
	cmd.Env = env
	out, err := cmd.Output()
	if err != nil {
		r.debug("%q command reported an error: %s", command, err.Error())
		r.debug("%q command output: %s", command, out)
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && len(exitErr.Stderr) > 0 {
			r.debug("%q stderr: %s", command, string(exitErr.Stderr))
		}
	}
	return out, err
}

func (r run) RunContext(ctx context.Context, command string, args ...string) ([]byte, error) {
	r.debug("Running cmd: '%s %s'", command, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, command, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		r.debug("'%s' command reported an error: %s", command, err.Error())
		r.debug("'%s' command output: %s", command, out)
	}
	return out, err
}

func (r run) RunContextParseOutput(ctx context.Context, stdoutH, stderrH func(string), command string, args ...string) error {
	var err error
	var stdoutP, stderrP io.ReadCloser
	var wg sync.WaitGroup

	closePipes := func() error {
		var err error
		if stderrP != nil {
			err = stderrP.Close()
		}
		if stdoutP != nil {
			err = errors.Join(err, stdoutP.Close())
		}
		return err
	}

	r.debug("Running cmd: '%s %s'", command, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, command, args...)
	if stdoutH != nil {
		stdoutP, err = cmd.StdoutPipe()
		if err != nil {
			r.debug("could not pipe stdout for command '%s': %s", command, err.Error())
			return err
		}
	}
	if stderrH != nil {
		stderrP, err = cmd.StderrPipe()
		if err != nil {
			r.debug("could not pipe stderr for command '%s': %s", command, err.Error())
			_ = closePipes()
			return err
		}
	}
	err = cmd.Start()
	if err != nil {
		r.debug("'%s' command reported an error: %s", command, err.Error())
		_ = closePipes()
		return err
	}

	if stdoutP != nil {
		wg.Add(1)
		go parseReader(&wg, stdoutP, stdoutH)
	}

	if stderrP != nil {
		wg.Add(1)
		go parseReader(&wg, stderrP, stderrH)
	}

	wg.Wait()
	err = cmd.Wait()
	if err != nil {
		r.debug("'%s' command exited with error: %s", command, err.Error())
		return err
	}

	return nil
}

func (r run) RunContextWithPipe(
	ctx context.Context, stdinPipeFn func(io.Writer) error, stdout,
	stderr io.Writer, workDir string, env []string, command string, args ...string,
) (err error) {
	r.debug("Running cmd: '%s %s'", command, strings.Join(args, " "))

	if stdinPipeFn == nil {
		return fmt.Errorf("undefined stdin pipe function (stdinPipeFn)")
	}

	cmd := exec.CommandContext(ctx, command, args...)
	cmd.Stdout = stdout
	cmd.Stderr = stderr

	if workDir != "" {
		cmd.Dir = workDir
	}

	if len(env) > 0 {
		cmd.Env = env
	}

	var stdinPipe io.WriteCloser
	if stdinPipe, err = cmd.StdinPipe(); err != nil {
		return fmt.Errorf("could not pipe stdin for command %q: %w", command, err)
	}

	if err = cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return fmt.Errorf("%q command reported an error on start: %w", command, err)
	}

	if err = stdinPipeFn(stdinPipe); err != nil {
		_ = stdinPipe.Close()
		cErr := cmd.Wait()
		return fmt.Errorf("command returned error: %w, pipe closed with: %w", cErr, err)
	}

	if err = stdinPipe.Close(); err != nil {
		_ = cmd.Wait()
		return fmt.Errorf("closing stdin pipe: %w", err)
	}

	if err = cmd.Wait(); err != nil {
		return fmt.Errorf("%q command returned an error: %w", command, err)
	}

	return nil
}

// Stderr returns what a command run by Run or RunEnv printed on its standard error before it failed, trimmed; empty
// if err is not the command's exit error or the command printed nothing there. Run and RunEnv return only the
// standard output; the standard error of a failed command is kept in the error (exec.ExitError).
func Stderr(err error) string {
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return strings.TrimSpace(string(exitErr.Stderr))
	}
	return ""
}

// OutputOf returns what a failed command printed, for its error: its standard error if it printed any, else its
// standard output, trimmed.
func OutputOf(out []byte, err error) string {
	if text := Stderr(err); text != "" {
		return text
	}
	return strings.TrimSpace(string(out))
}

func (r run) debug(msg string, args ...any) {
	if r.logger != nil {
		r.logger.Debug(msg, args...)
	}
}

func parseReader(wg *sync.WaitGroup, reader io.Reader, parser func(string)) {
	scanner := bufio.NewScanner(reader)
	scanner.Split(scanLines)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		parser(line)
	}
	wg.Done()
}

// scanLine is a port form the bufio.ScanLines including '/r' rune as a line break
func scanLines(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	newLine := func(c rune) bool {
		if c == '\n' || c == '\r' {
			return true
		}
		return false
	}
	if i := bytes.IndexFunc(data, newLine); i >= 0 {
		return i + 1, data[0:i], nil
	}
	// If we're at EOF, we have a final, non-terminated line. Return it.
	if atEOF {
		return len(data), data, nil
	}
	// Request more data.
	return 0, nil, nil
}
