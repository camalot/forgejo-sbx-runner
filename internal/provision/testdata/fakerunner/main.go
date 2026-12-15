// Command fakerunner stands in for forgejo-runner in the sandbox end-to-end
// test. It checks that the guest environment bootstrap.ps1 built is what the
// real runner would need, and mimics the log line the host waits for.
package main

import (
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"time"
)

func logf(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "fakerunner: "+format+"\n", a...)
}

func check(name string, err error) {
	if err != nil {
		logf("FAIL %s: %v", name, err)
		return
	}
	logf("ok %s", name)
}

func main() {
	if len(os.Args) != 5 || os.Args[1] != "one-job" || os.Args[2] != "--wait" || os.Args[3] != "-c" {
		logf("FAIL unexpected arguments: %v", os.Args[1:])
		os.Exit(2)
	}
	cfgPath := os.Args[4]

	cfg, err := os.ReadFile(cfgPath)
	check("read config.yml", err)

	// The token must be referenced by file URL, and that file must be readable.
	var tokenURL string
	for _, line := range strings.Split(string(cfg), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "token_url:"); ok && k == "" {
			tokenURL = strings.TrimSpace(v)
		}
	}
	u, err := url.Parse(tokenURL)
	check("token_url parses ("+tokenURL+")", err)
	if err == nil {
		tok, err := os.ReadFile(strings.TrimPrefix(u.Path, "/"))
		if err == nil && len(strings.TrimSpace(string(tok))) == 0 {
			err = fmt.Errorf("token file is empty")
		}
		check("token file readable", err)
	}

	_, err = exec.LookPath("hello.cmd")
	check("zip tool on PATH (hello.cmd)", err)
	_, err = os.Stat(`C:\tools\marker\marker.txt`)
	check("script tool ran (marker.txt)", err)
	for _, name := range []string{"HOME", "RUNNER_TOOL_CACHE", "TEMP"} {
		if !strings.HasPrefix(os.Getenv(name), `C:\work`) {
			logf("FAIL %s = %q, want a path under C:\\work", name, os.Getenv(name))
		} else {
			logf("ok %s", name)
		}
	}

	// in\ is shared read-only: writing must fail.
	if f, err := os.Create(`C:\sbx\in\should-not-exist`); err == nil {
		f.Close()
		logf("FAIL C:\\sbx\\in is writable")
	} else {
		logf("ok in\\ is read-only")
	}

	// The line bootstrap.ps1 watches for. Logrus writes to stderr.
	logf(`level=info msg="single task poller successfully fetched one task from https://forgejo.invalid"`)
	time.Sleep(4 * time.Second)
	logf("done")
}
