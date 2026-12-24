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

package runner_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/suse/elemental/v3/pkg/log"
	sysmock "github.com/suse/elemental/v3/pkg/sys/mock"
	"github.com/suse/elemental/v3/pkg/sys/runner"
	"github.com/suse/elemental/v3/pkg/sys/vfs"
)

func TestRunnerSuite(t *testing.T) {
	RegisterFailHandler(Fail)
	RunSpecs(t, "Runner test suite")
}

var _ = Describe("Runner", Label("runner"), func() {
	It("Runs commands on the real Runner", func() {
		r := runner.NewRunner()
		_, err := r.Run("pwd")
		Expect(err).To(BeNil())
	})
	It("Runs commands with env vars on the real Runner", func() {
		r := runner.NewRunner()
		stdOut, err := r.RunEnv("bash", []string{"FOO=BAR"}, "-c", "echo $FOO")
		Expect(err).ShouldNot(HaveOccurred())
		Expect(string(stdOut)).To(Equal("BAR\n"))
	})
	It("logs the command when on debug", func() {
		memLog := &bytes.Buffer{}
		logger := log.New(log.WithBuffer(memLog))
		logger.SetLevel(log.DebugLevel())
		r := runner.NewRunner(runner.WithLogger(logger))
		_, err := r.Run("echo", "-n", "Some message")
		Expect(err).To(BeNil())
		Expect(memLog.String()).To(ContainSubstring("echo -n Some message"))
	})
	It("logs when command is not found in debug mode", func() {
		memLog := &bytes.Buffer{}
		logger := log.New(log.WithBuffer(memLog))
		logger.SetLevel(log.DebugLevel())
		r := runner.NewRunner(runner.WithLogger(logger))
		_, err := r.Run("IAmMissing")
		Expect(err).NotTo(BeNil())
		Expect(memLog.String()).To(ContainSubstring("not found"))
	})
	It("keeps the standard error of a failed command for its error", func() {
		r := runner.NewRunner()
		out, err := r.Run("sh", "-c", "echo partial; echo 'Operation not permitted' >&2; exit 1")
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(Equal("partial\n"))
		Expect(runner.Stderr(err)).To(Equal("Operation not permitted"))
		Expect(runner.OutputOf(out, err)).To(Equal("Operation not permitted"))
	})
	It("gives the standard output of a failed command that printed nothing on its standard error", func() {
		r := runner.NewRunner()
		out, err := r.Run("sh", "-c", "echo 'only here'; exit 3")
		Expect(err).To(HaveOccurred())
		Expect(runner.Stderr(err)).To(BeEmpty())
		Expect(runner.OutputOf(out, err)).To(Equal("only here"))
	})
	It("gives no standard error for an error that is not a command's exit", func() {
		_, err := runner.NewRunner().Run("IAmMissing")
		Expect(err).To(HaveOccurred())
		Expect(runner.Stderr(err)).To(BeEmpty())
		Expect(runner.Stderr(nil)).To(BeEmpty())
		Expect(runner.OutputOf([]byte(" out \n"), nil)).To(Equal("out"))
	})
	It("runs a command with context and it can be cancelled", func() {
		r := runner.NewRunner()
		ctx, cancel := context.WithCancel(context.Background())

		var wg sync.WaitGroup
		var err error

		runWrapper := func() {
			_, err = r.RunContext(ctx, "sleep", "300")
			wg.Done()
		}
		before := time.Now()
		wg.Add(1)
		go runWrapper()
		time.Sleep(300 * time.Millisecond)
		cancel()
		wg.Wait()

		Expect(time.Now().After(before.Add(300 * time.Millisecond))).To(BeTrue())
		Expect(time.Now().Before(before.Add(1 * time.Second))).To(BeTrue())
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("killed"))
	})
	It("runs a command with context, it can be cancelled and parses output in real time", func() {
		r := runner.NewRunner()
		ctx, cancel := context.WithCancel(context.Background())

		var wg sync.WaitGroup
		var err error
		var stderr, stdout []string

		stdoutH := func(line string) {
			stdout = append(stdout, line)
		}
		stderrH := func(line string) {
			stderr = append(stderr, line)
		}

		runWrapper := func() {
			err = r.RunContextParseOutput(ctx, stdoutH, stderrH, "sh", "-c", "while true; do echo stdout; echo stderr 1>&2; sleep 1; done")
			wg.Done()
		}
		before := time.Now()
		wg.Add(1)
		go runWrapper()
		time.Sleep(2100 * time.Millisecond)
		cancel()
		wg.Wait()

		now := time.Now()
		Expect(now.After(before.Add(2100 * time.Millisecond))).To(BeTrue())
		Expect(now.Before(before.Add(3100 * time.Millisecond))).To(BeTrue())
		Expect(err).NotTo(BeNil())
		Expect(err.Error()).To(ContainSubstring("killed"))
		Expect(len(stdout)).To(Equal(3))
		Expect(slices.Contains(stdout, "stdout")).To(BeTrue())
		Expect(len(stderr)).To(Equal(3))
		Expect(slices.Contains(stderr, "stderr")).To(BeTrue())
	})
	It("runs a command getting input from a pipe in a specific working directory", func() {
		tfs, cleanup, err := sysmock.TestFS(nil)
		Expect(err).NotTo(HaveOccurred())
		defer cleanup()

		workDir := "/tmp/workDir"
		Expect(vfs.MkdirAll(tfs, workDir, vfs.DirPerm)).To(Succeed())
		Expect(tfs.WriteFile(filepath.Join(workDir, "secondLine"), []byte("Second line\n"), vfs.FilePerm)).To(Succeed())

		// buffer to store the stdout of the command
		buff := &bytes.Buffer{}

		r := runner.NewRunner()

		callback := func(stdin io.Writer) error {
			_, err := io.WriteString(stdin, "First line\n")
			return err
		}
		workDir, err = tfs.RawPath(workDir)
		Expect(err).NotTo(HaveOccurred())

		// Reads first line from the standard input and the second line from a file in the working directory
		Expect(r.RunContextWithPipe(context.Background(), callback, buff, nil, workDir, nil, "cat", "-", "secondLine")).To(Succeed())
		Expect(buff.String()).To(ContainSubstring("First line\nSecond line\n"))
	})
	It("runs a command getting input from a piped process and the input process fails", func() {
		r := runner.NewRunner()

		callback := func(_ io.Writer) error {
			return fmt.Errorf("testing error out")
		}

		Expect(r.RunContextWithPipe(context.Background(), callback, nil, nil, "", nil, "cat", "-")).To(
			MatchError(ContainSubstring("testing error out")),
		)
	})
})
