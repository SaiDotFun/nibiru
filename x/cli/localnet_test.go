package main_test

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/net"
	svrcmd "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/cmd"
	nibid "github.com/NibiruChain/nibiru/v2/x/cli"
)

// TestMain lets a test run this test binary as the nibiru command, so the
// localnet script can start a real node without a separate build.
func TestMain(m *testing.M) {
	if os.Getenv("NIBIRU_TEST_RUN_CLI") == "" {
		os.Exit(m.Run())
	}
	rootCmd, _ := nibid.NewRootCmdNamed("nibiru")
	if err := svrcmd.Execute(rootCmd, "", app.DefaultNodeHome); err != nil {
		os.Exit(1)
	}
}

// stopFunctions returns the node-stopping functions of the embedded localnet
// script, which sit between BEGIN and END markers.
func stopFunctions(t *testing.T) string {
	t.Helper()
	bz, err := os.ReadFile("localnet.sh")
	require.NoError(t, err)
	_, after, ok := strings.Cut(string(bz), "# BEGIN stop_running_nodes\n")
	require.True(t, ok)
	body, _, ok := strings.Cut(after, "# END stop_running_nodes\n")
	require.True(t, ok)
	return body
}

type fakeNode struct {
	cmd  *exec.Cmd
	done chan struct{}
}

func (f fakeNode) pid() string { return fmt.Sprint(f.cmd.Process.Pid) }

func (f fakeNode) exited() bool {
	select {
	case <-f.done:
		return true
	default:
		return false
	}
}

// spawnFake runs bash under the name of the binary and waits on stdin. The
// arguments and environment are in /proc when it returns, because Start waits
// for exec.
func spawnFake(t *testing.T, dir, cwd, name string, fake ...string) fakeNode {
	t.Helper()
	return spawnFakeWithEnv(t, dir, cwd, name, nil, fake...)
}

func spawnFakeWithEnv(t *testing.T, dir, cwd, name string, env []string, fake ...string) fakeNode {
	t.Helper()
	bashPath, err := exec.LookPath("bash")
	require.NoError(t, err)
	bin := filepath.Join(dir, name)
	_ = os.Remove(bin)
	require.NoError(t, os.Symlink(bashPath, bin))
	// `bash -s` reads its script from stdin, so it waits on the open pipe and
	// the fake arguments become positional parameters.
	args := []string{"-s", "--"}
	if name == "nibiru-bft" {
		// BFT fixtures begin with a command word. Bash accepts the rest as
		// positional parameters without a synthetic flag delimiter.
		args = []string{"-s"}
	}
	cmd := exec.Command(bin, append(args, fake...)...)
	cmd.Dir = cwd
	cmd.Env = append(cmd.Environ(), "CMTHOME=", "TMHOME=")
	cmd.Env = append(cmd.Env, env...)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stdin.Close() })
	require.NoError(t, cmd.Start())
	f := fakeNode{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(f.done) }()
	// Wait for the exit too. The next test scans all of /proc, and a node that is
	// still exiting there has a home that cannot be read.
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		<-f.done
	})
	return f
}

// waitForOpenFile waits until bash has opened path on fd 3.
func waitForOpenFile(t *testing.T, f fakeNode, path string) {
	t.Helper()
	want, err := filepath.EvalSymlinks(path)
	require.NoError(t, err)
	require.Eventually(t, func() bool {
		got, _ := os.Readlink("/proc/" + f.pid() + "/fd/3")
		return got == want
	}, 5*time.Second, 5*time.Millisecond, path)
}

func runStopScript(t *testing.T, home, call string) (string, error) {
	t.Helper()
	script := "set -Eeuo pipefail\necho_error() { echo \"$@\" >&2; }\n" +
		"HOME=" + t.TempDir() + "\nCHAIN_DIR='" + home + "'\n" +
		stopFunctions(t) + "\n" + call + "\n"
	out, err := exec.Command("bash", "-c", script).CombinedOutput()
	return string(out), err
}

// The localnet script checks both binary names, matches the real start
// command, compares canonical homes, and waits for nodes to exit.
func TestLocalnetScriptStopsNodesUnderBothNames(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip("sleep not found")
	}
	if _, err := os.Stat("/proc/self"); err != nil {
		t.Skip("no /proc")
	}
	dir := t.TempDir()
	root := t.TempDir()
	home := filepath.Join(root, "my home") // a space in the path
	require.NoError(t, os.MkdirAll(home, 0o755))
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(home, link))
	other := filepath.Join(root, "other")
	require.NoError(t, os.MkdirAll(other, 0o755))

	same := map[string]fakeNode{
		"nibiru start --home":          spawnFake(t, dir, root, "nibiru", "start", "--home", home),
		"nibid node start --home=/":    spawnFake(t, dir, root, "nibid", "node", "start", "--home="+home+"/"),
		"dot suffix":                   spawnFake(t, dir, root, "nibid", "start", "--home", home+"/."),
		"symlink":                      spawnFake(t, dir, root, "nibiru", "start", "--home="+link),
		"relative":                     spawnFake(t, dir, root, "nibiru", "start", "--home", "./my home/../my home"),
		"home before command":          spawnFake(t, dir, root, "nibid", "--home", home, "start"),
		"flags after start":            spawnFake(t, dir, root, "nibiru", "start", "--pruning", "nothing", "--home", home),
		"flags between node and start": spawnFake(t, dir, root, "nibiru", "node", "--home", home, "start"),
		"flags at every level":         spawnFake(t, dir, root, "nibid", "--log_level", "debug", "node", "--home="+home, "--trace", "start", "--pruning", "nothing"),
		"unknown flag before start":    spawnFake(t, dir, root, "nibid", "--future-flag", "x", "start", "--home", home),
		"split consensus node":         spawnFake(t, dir, root, "nibiru-bft", "node", "--home", home, "--proxy_app", "unix://"+home+"/abci.sock"),
		"CMTHOME wins over both":       spawnFakeWithEnv(t, dir, root, "nibiru-bft", []string{"CMTHOME=" + home, "TMHOME=" + other}, "node", "--home", other),
		"TMHOME wins over flag":        spawnFakeWithEnv(t, dir, root, "nibiru-bft", []string{"TMHOME=./my home"}, "node", "--home", other),
		"BFT home before delimiter":    spawnFake(t, dir, root, "nibiru-bft", "run", "--home", home, "--", "--home", other),
	}
	untouched := map[string]fakeNode{
		"other home":                spawnFake(t, dir, root, "nibiru", "start", "--home", other),
		"query":                     spawnFake(t, dir, root, "nibid", "q", "bank", "--home", home),
		"start as an arg":           spawnFake(t, dir, root, "nibid", "keys", "add", "start", "--home", home),
		"keys add start, any flags": spawnFake(t, dir, root, "nibiru", "--home", home, "keys", "add", "start"),
		"start in a value":          spawnFake(t, dir, root, "nibid", "q", "wasm", "--node", "start", "--home", home),
		"bft other home":            spawnFake(t, dir, root, "nibiru-bft", "node", "--home", other),
		"bft CMTHOME elsewhere":     spawnFakeWithEnv(t, dir, root, "nibiru-bft", []string{"CMTHOME=" + other, "TMHOME=" + home}, "node", "--home", home),
		"bft TMHOME elsewhere":      spawnFakeWithEnv(t, dir, root, "nibiru-bft", []string{"TMHOME=" + other}, "node", "--home", home),
		"bft positional home":       spawnFake(t, dir, root, "nibiru-bft", "node", "--home", other, "--", "--home", home),
		"bft home in a flag value":  spawnFake(t, dir, root, "nibiru-bft", "node", "--home", other, "--moniker", "--home="+home),
		"bft version":               spawnFake(t, dir, root, "nibiru-bft", "version", "--home", home),
	}

	out, err := runStopScript(t, home, "running_node_pids")
	require.NoError(t, err, out)
	want := []string{}
	for _, f := range same {
		want = append(want, f.pid())
	}
	for name, f := range same {
		require.Contains(t, strings.Fields(out), f.pid(), name)
	}
	require.ElementsMatch(t, want, strings.Fields(out))

	out, err = runStopScript(t, home, "stop_running_nodes")
	require.NoError(t, err, out)
	for name, f := range same {
		require.Eventually(t, f.exited, 5*time.Second, 50*time.Millisecond, name)
	}
	for name, f := range untouched {
		require.False(t, f.exited(), name)
	}
}

// The default home applies when a node has no --home flag, and a node whose
// home cannot be determined aborts the script.
func TestLocalnetScriptDefaultHomeAndUnsafe(t *testing.T) {
	if _, err := os.Stat("/proc/self"); err != nil {
		t.Skip("no /proc")
	}
	dir := t.TempDir()
	// runStopScript sets HOME to a fresh temp dir; read it back to match.
	script := func(call string) string {
		return "set -Eeuo pipefail\necho_error() { echo \"$@\" >&2; }\n" +
			"HOME='" + dir + "'\nCHAIN_DIR=\"$HOME/.nibid\"\n" +
			stopFunctions(t) + "\n" + call + "\n"
	}
	def := spawnFake(t, dir, dir, "nibiru", "start")
	bftDef := spawnFakeWithEnv(t, dir, dir, "nibiru-bft", []string{"HOME=" + dir}, "node")
	out, err := exec.Command("bash", "-c", script("running_node_pids")).Output()
	require.NoError(t, err)
	require.Equal(t, []string{def.pid()}, strings.Fields(string(out)))
	matched, err := runStopScript(t, filepath.Join(dir, ".cometbft"), "running_node_pids")
	require.NoError(t, err, matched)
	require.Equal(t, bftDef.pid(), strings.TrimSpace(matched))

	// A --home flag without a value cannot be resolved: abort, kill nothing.
	for _, f := range []fakeNode{def, bftDef} {
		_ = f.cmd.Process.Kill()
		require.Eventually(t, f.exited, 5*time.Second, 50*time.Millisecond)
	}
	bad := spawnFake(t, dir, dir, "nibid", "start", "--home")
	co, err := exec.Command("bash", "-c", script("stop_running_nodes")).CombinedOutput()
	require.Error(t, err)
	require.Contains(t, string(co), "could not be determined")
	require.False(t, bad.exited())
}

func requireSplitBash(t *testing.T) string {
	t.Helper()
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash not found")
	}
	if exec.Command(bash, "-c", "(( BASH_VERSINFO[0] > 5 || (BASH_VERSINFO[0] == 5 && BASH_VERSINFO[1] >= 1) ))").Run() != nil {
		t.Skip("split mode needs Bash 5.1")
	}
	return bash
}

func TestLocalnetScriptSplitPreflightPreservesExistingState(t *testing.T) {
	bash := requireSplitBash(t)
	for _, tc := range []struct {
		name, transport, missing, message string
		busyPort                          bool
	}{
		{"app binary", "unix", "nibiru", "needs the app binary", false},
		{"BFT binary", "unix", "nibiru-bft", "needs nibiru-bft", false},
		{"TCP readiness tool", "tcp", "ss", "needs ss", false},
		{"occupied TCP port", "tcp", "", "already in use", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			calls := filepath.Join(dir, "calls")
			for _, tool := range []string{"nibiru", "nibiru-bft", "ss", "sort"} {
				if tool == tc.missing {
					continue
				}
				stub := "#!/bin/bash\nprintf '%s\\n' \"${0##*/} $*\" >> \"$CALLS\"\n"
				if tc.busyPort && tool == "ss" {
					stub += "printf '%s\\n' 'LISTEN 0 4096 0.0.0.0:26658 0.0.0.0:*'\n"
				}
				require.NoError(t, os.WriteFile(filepath.Join(dir, tool), []byte(stub), 0o700))
			}
			home := filepath.Join(dir, "chain")
			genesis := filepath.Join(home, "config", "genesis.json")
			require.NoError(t, os.MkdirAll(filepath.Dir(genesis), 0o755))
			require.NoError(t, os.WriteFile(genesis, []byte("existing genesis"), 0o600))

			cmd := exec.Command(bash, "localnet.sh", "--split", tc.transport)
			cmd.Env = []string{
				"PATH=" + dir, "NIBIRU_LOCALNET_HOME=" + home, "CALLS=" + calls,
				"BINARY=nibiru", "BFT_BINARY=nibiru-bft",
			}
			output, err := cmd.CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(output), tc.message)
			if tc.busyPort {
				recorded, err := os.ReadFile(calls)
				require.NoError(t, err)
				require.Contains(t, string(recorded), "ss -Hlntep sport = :26658")
				require.NotContains(t, string(recorded), "nibiru", "no node command should run")
			} else {
				require.NoFileExists(t, calls, "no scanner or node command should run")
			}
			contents, err := os.ReadFile(genesis)
			require.NoError(t, err)
			require.Equal(t, "existing genesis", string(contents))
		})
	}
}

// --from starts a copy of a prepared home and never replaces an existing one.
func TestLocalnetScriptFromPreparedHome(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	dir := t.TempDir()
	writeFile := func(path, contents string, mode os.FileMode) {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(contents), mode))
	}
	calls := filepath.Join(dir, "calls")
	writeFile(filepath.Join(dir, "nibiru"), "#!/bin/bash\necho \"$*\" >> \"$CALLS\"\n", 0o700)
	prepared := filepath.Join(dir, "prepared")
	preparedGenesis := `{"chain_id":"nibiru-localnet-0"}`
	writeFile(filepath.Join(prepared, "config", "genesis.json"), preparedGenesis, 0o600)
	other := filepath.Join(dir, "other")
	writeFile(filepath.Join(other, "config", "genesis.json"), `{"chain_id":"cataclysm-1"}`, 0o600)
	used := filepath.Join(dir, "used")
	writeFile(filepath.Join(used, "keyring-test", "key"), "keep", 0o600)

	run := func(home string, args ...string) (string, error) {
		cmd := exec.Command("bash", append([]string{"localnet.sh"}, args...)...)
		cmd.Env = append(cmd.Environ(), "PATH="+dir+":"+os.Getenv("PATH"),
			"BINARY=nibiru", "NIBIRU_LOCALNET_HOME="+home, "CALLS="+calls)
		output, err := cmd.CombinedOutput()
		return string(output), err
	}

	for _, tc := range []struct {
		home, message string
		args          []string
	}{
		{used, "is not empty", []string{"--from", prepared}},
		{filepath.Join(dir, "new"), "is not a prepared", []string{"--from", other}},
		{filepath.Join(dir, "new"), "uses a finished genesis", []string{"--from", prepared, "--wasm", "a.wasm"}},
	} {
		output, err := run(tc.home, tc.args...)
		require.Error(t, err)
		require.Contains(t, output, tc.message)
	}
	require.NoFileExists(t, calls, "a rejected home must not start or reset a node")
	kept, err := os.ReadFile(filepath.Join(used, "keyring-test", "key"))
	require.NoError(t, err)
	require.Equal(t, "keep", string(kept))

	home := filepath.Join(dir, "new")
	output, err := run(home, "--from", prepared)
	require.NoError(t, err, output)
	copied, err := os.ReadFile(filepath.Join(home, "config", "genesis.json"))
	require.NoError(t, err)
	require.Equal(t, preparedGenesis, string(copied))
	recorded, err := os.ReadFile(calls)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(recorded), "\n"), "only the start command should run")
	require.Contains(t, string(recorded), "start --home "+home)
}

// A failed genesis step must fail the script. Otherwise --setup-only reports a
// home that cannot start as prepared.
func TestLocalnetScriptSetupOnlyFailsWithGenesis(t *testing.T) {
	for _, tool := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	const fakeNibiru = `#!/bin/bash
case "$*" in
  init*)
    mkdir -p "$NIBIRU_LOCALNET_HOME/config"
    cd "$NIBIRU_LOCALNET_HOME/config"
    echo '{}' >genesis.json
    touch app.toml client.toml
    ;;
  "genesis $FAIL_STEP "*) exit 1 ;;
esac
`
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "nibiru"), []byte(fakeNibiru), 0o700))
	for _, step := range []string{"gentx", "collect-gentxs", "none"} {
		t.Run(step, func(t *testing.T) {
			cmd := exec.Command("bash", "localnet.sh", "--setup-only")
			cmd.Env = append(cmd.Environ(), "PATH="+dir+":"+os.Getenv("PATH"),
				"BINARY=nibiru", "NIBIRU_LOCALNET_HOME="+filepath.Join(t.TempDir(), "home"), "FAIL_STEP="+step)
			output, err := cmd.CombinedOutput()
			if step == "none" {
				require.NoError(t, err, string(output))
				require.Contains(t, string(output), "Prepared ")
				return
			}
			var exitErr *exec.ExitError
			require.ErrorAs(t, err, &exitErr, string(output))
			require.Equal(t, 1, exitErr.ExitCode())
			require.NotContains(t, string(output), "Prepared ")
		})
	}
}

// A real node must start from a copy of a home prepared with --wasm and serve
// the stored contract.
func TestLocalnetScriptStartsNodeWithWasmGenesis(t *testing.T) {
	for _, tool := range []string{"bash", "jq", "openssl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("%s is not installed", tool)
		}
	}
	const wasmFile = "../wasm/testdata/burner.wasm"
	contract, err := os.ReadFile(wasmFile)
	require.NoError(t, err)
	testBinary, err := os.Executable()
	require.NoError(t, err)
	port, err := net.GetFreePort()
	require.NoError(t, err)
	rpc := fmt.Sprintf("tcp://127.0.0.1:%d", port)

	// The node serves only RPC, on a free port, so it can run beside others.
	// goleveldb also works in a test binary built without the pebbledb tag.
	dir := t.TempDir()
	wrapper := fmt.Sprintf(`#!/bin/bash
export NIBIRU_TEST_RUN_CLI=1
if [[ "$1" == start ]]; then
  set -- "$@" --db_backend goleveldb --rpc.laddr %s --p2p.laddr tcp://127.0.0.1:0 --rpc.pprof_laddr= \
    --grpc.enable=false --grpc-web.enable=false --api.enable=false --json-rpc.enable=false
fi
exec %q "$@"
`, rpc, testBinary)
	nibiru := filepath.Join(dir, "nibiru")
	require.NoError(t, os.WriteFile(nibiru, []byte(wrapper), 0o700))
	prepared, home := filepath.Join(dir, "prepared"), filepath.Join(dir, "home")
	script := func(home string, args ...string) *exec.Cmd {
		cmd := exec.Command("bash", append([]string{"localnet.sh", "--log-level", "error"}, args...)...)
		cmd.Env = append(cmd.Environ(), "BINARY="+nibiru, "NIBIRU_LOCALNET_HOME="+home)
		return cmd
	}

	output, err := script(prepared, "--setup-only", "--wasm", wasmFile).CombinedOutput()
	require.NoError(t, err, string(output))

	logPath := filepath.Join(dir, "node.log")
	logFile, err := os.Create(logPath)
	require.NoError(t, err)
	defer logFile.Close()
	node := script(home, "--from", prepared)
	node.Stdout, node.Stderr = logFile, logFile
	require.NoError(t, node.Start())
	exited := make(chan struct{})
	go func() { _ = node.Wait(); close(exited) }()
	t.Cleanup(func() {
		_ = node.Process.Kill()
		<-exited
	})

	// A query works from the first block on.
	stored := filepath.Join(dir, "stored.wasm")
	deadline := time.Now().Add(time.Minute)
	for {
		output, err = exec.Command(nibiru, "query", "wasm", "code", "1", stored,
			"--node", rpc, "--home", home).CombinedOutput()
		if err == nil {
			break
		}
		select {
		case <-exited:
			deadline = time.Time{}
		case <-time.After(200 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			nodeLog, _ := os.ReadFile(logPath)
			require.FailNow(t, "the node did not serve the contract", "query: %s\nnode: %s", output, nodeLog)
		}
	}
	got, err := os.ReadFile(stored)
	require.NoError(t, err)
	require.Equal(t, contract, got)
}

func TestLocalnetScriptChecksTCPBindBeforeStoppingNodes(t *testing.T) {
	requireSplitBash(t)
	const fixture = `
SPLIT=tcp ABCI_TCP_ENDPOINT=127.0.0.1:26658
running_node_pids() {
  if [[ ! -e "$CHAIN_DIR/stopped" ]]; then echo 12345; fi
}
open_file_pids() { :; }
kill() { echo NODE_SIGNALED; : >"$CHAIN_DIR/stopped"; }
ss() {
  [[ "$*" == "-Hlntep sport = :26658" ]] || return 2
  if [[ -e "$CHAIN_DIR/stopped" ]]; then
    printf '%s\n' "$AFTER_STOP_LISTENER"
  else
    printf '%s\n' "$LISTENER"
  fi
}
stop_running_nodes
echo RESET
`
	for _, tc := range []struct {
		name, address, details, afterStopAddress string
		canRestart                               bool
	}{
		{"different loopback address", "127.0.0.2:26658", "", "127.0.0.2:26658", true},
		{"target address", "127.0.0.1:26658", "", "", false},
		{"IPv4 wildcard", "0.0.0.0:26658", "", "", false},
		{"dual-stack wildcard", "*:26658", "v6only:0", "", false},
		{"IPv6-only wildcard", "[::]:26658", "v6only:1", "", true},
		{"mapped loopback address", "[::ffff:127.0.0.1]:26658", "v6only:0", "", false},
		{"mapped IPv4 wildcard", "[::ffff:0.0.0.0]:26658", "v6only:0", "", false},
		{"prior localnet", "127.0.0.1:26658", `users:(("nibiru",pid=12345,fd=7)) uid:1000`, "", true},
		{"foreign owner", "127.0.0.1:26658", `users:(("nibiru",pid=123456,fd=7))`, "", false},
		{"shared listener", "127.0.0.1:26658", `users:(("nibiru",pid=12345,fd=7),("other",pid=12346,fd=8))`, "", false},
		{"port taken during shutdown", "127.0.0.1:26658", `users:(("nibiru",pid=12345,fd=7))`, "127.0.0.1:26658", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener := fmt.Sprintf("LISTEN 0 4096 %s *:* %s", tc.address, tc.details)
			var afterStop string
			if tc.afterStopAddress != "" {
				afterStop = fmt.Sprintf("LISTEN 0 4096 %s *:*", tc.afterStopAddress)
			}
			out, err := runStopScript(t, t.TempDir(), fmt.Sprintf("LISTENER=%q\nAFTER_STOP_LISTENER=%q\n%s", listener, afterStop, fixture))
			if tc.canRestart {
				require.NoError(t, err, out)
				require.Contains(t, out, "NODE_SIGNALED\nRESET")
			} else {
				require.Error(t, err, out)
				require.Contains(t, out, "already in use")
				if tc.afterStopAddress == "" {
					require.NotContains(t, out, "NODE_SIGNALED")
				} else {
					require.Contains(t, out, "NODE_SIGNALED")
				}
				require.NotContains(t, out, "RESET")
			}
		})
	}
}

func TestLocalnetScriptRechecksTCPAfterFileScanWithoutPriorNode(t *testing.T) {
	requireSplitBash(t)
	const fixture = `
SPLIT=tcp ABCI_TCP_ENDPOINT=127.0.0.1:26658
running_node_pids() { :; }
open_file_pids() { : >"$CHAIN_DIR/port-occupied"; }
kill() { echo NODE_SIGNALED; }
ss() {
  if [[ -e "$CHAIN_DIR/port-occupied" ]]; then
    echo 'LISTEN 0 4096 127.0.0.1:26658 *:*'
  fi
}
stop_running_nodes
echo RESET
`
	out, err := runStopScript(t, t.TempDir(), fixture)
	require.Error(t, err, out)
	require.Contains(t, out, "already in use")
	require.NotContains(t, out, "NODE_SIGNALED")
	require.NotContains(t, out, "RESET")
}

func TestLocalnetScriptTCPReadyOnlyForAppListener(t *testing.T) {
	bash := requireSplitBash(t)
	source, err := os.ReadFile("localnet.sh")
	require.NoError(t, err)
	_, startup, found := strings.Cut(string(source), "# Start the network\n")
	require.True(t, found)

	const fixture = `
set -Eeuo pipefail
echo_info() { echo "$*"; }
echo_error() { echo "$*" >&2; }
BINARY=app BFT_BINARY="$1/bft" CHAIN_DIR="$1" CHAIN_ID=test LOG_LEVEL=info
SPLIT=tcp ABCI_TCP_ENDPOINT=127.0.0.1:26658 MODE="$2"
app() { exec sleep 30; }
seq() { echo 1; }
ss() {
  [[ "$*" == "-Hltnp src $ABCI_TCP_ENDPOINT" ]] || return 1
  local owner="$APP_PID"
  if [[ "$MODE" == foreign ]]; then owner="${owner}0"; fi
  printf 'LISTEN 0 4096 %s 0.0.0.0:* users:(("app",pid=%s,fd=3))\n' "$ABCI_TCP_ENDPOINT" "$owner"
}
`
	for _, mode := range []string{"app", "foreign"} {
		t.Run(mode, func(t *testing.T) {
			dir := t.TempDir()
			bft := []byte("#!/bin/bash\necho BFT_STARTED\nsleep 0.25\n")
			require.NoError(t, os.WriteFile(filepath.Join(dir, "bft"), bft, 0o700))
			output, err := exec.Command(bash, "-c", fixture+startup, "localnet", dir, mode).CombinedOutput()
			if mode == "app" {
				require.NoError(t, err, string(output))
				require.Contains(t, string(output), "BFT_STARTED")
			} else {
				require.Error(t, err, string(output))
				require.Contains(t, string(output), "did not listen")
				require.NotContains(t, string(output), "BFT_STARTED")
			}
		})
	}
}

func TestLocalnetScriptWithoutProcfsChecksBFTDataHolders(t *testing.T) {
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("bash not found")
	}
	home := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(home, "data"), 0o755))
	const fixture = `
has_procfs() { return 1; }
ps() {
  if [[ "$1" == -axo ]]; then
    echo "12345 /usr/local/bin/nibiru-bft node --home=/another/home"
  else
    echo nibiru-bft
  fi
}
lsof() {
  [[ $# == 3 && "$1" == -t && "$2" == +D && "$3" -ef "$CHAIN_DIR/data" ]] || return 2
  if [[ "${BFT_HOLDS_DATA:-}" == yes ]]; then
    echo 12345
  else
    return 1
  fi
}
kill() { echo BFT_SIGNALED; }
`
	out, err := runStopScript(t, home, fixture+"\nstop_running_nodes\necho RESET")
	require.NoError(t, err, out)
	require.Equal(t, "RESET", strings.TrimSpace(out))

	out, err = runStopScript(t, home, fixture+"\nBFT_HOLDS_DATA=yes\nstop_running_nodes\necho RESET")
	require.Error(t, err, out)
	require.Contains(t, out, "12345 nibiru-bft")
	require.NotContains(t, out, "BFT_SIGNALED")
	require.NotContains(t, out, "RESET")
}

// A process that holds a file open under <home>/data and is not an identified
// node blocks the reset: the script names it, exits non-zero, and kills and
// deletes nothing. An identified node that holds the files is stopped as a
// node, and the reset proceeds.
func TestLocalnetScriptHoldersBlockButNodesStop(t *testing.T) {
	if _, err := os.Stat("/proc/self"); err != nil {
		t.Skip("no /proc")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data"), 0o755))
	lock := filepath.Join(home, "data", "LOCK")
	require.NoError(t, os.WriteFile(lock, nil, 0o644))
	elsewhere := filepath.Join(root, "other", "data", "LOCK")
	require.NoError(t, os.MkdirAll(filepath.Dir(elsewhere), 0o755))
	require.NoError(t, os.WriteFile(elsewhere, nil, 0o644))
	// A link to the home must resolve to the same data directory.
	link := filepath.Join(root, "link")
	require.NoError(t, os.Symlink(home, link))

	// A holder runs bash with the file open on fd 3 and no child that would
	// inherit it. It waits on a stdin pipe. name is the process name.
	holder := func(name, path string) fakeNode {
		bashPath, err := exec.LookPath("bash")
		require.NoError(t, err)
		bin := filepath.Join(t.TempDir(), name)
		require.NoError(t, os.Symlink(bashPath, bin))
		cmd := exec.Command(bin, "-c", `exec 3<"$1"; read -r _`, "x", path)
		stdin, err := cmd.StdinPipe()
		require.NoError(t, err)
		t.Cleanup(func() { _ = stdin.Close() })
		require.NoError(t, cmd.Start())
		f := fakeNode{cmd: cmd, done: make(chan struct{})}
		go func() { _ = cmd.Wait(); close(f.done) }()
		t.Cleanup(func() { _ = cmd.Process.Kill() })
		return f
	}
	hold := holder("backup-tool", lock)
	away := holder("backup-tool", elsewhere)
	waitForOpenFile(t, hold, lock)
	waitForOpenFile(t, away, elsewhere)

	// The scan sees the holder, through the symlink too.
	for _, chain := range []string{home, link} {
		out, err := runStopScript(t, chain, "open_file_pids")
		require.NoError(t, err, out)
		require.Equal(t, []string{hold.pid()}, strings.Fields(out), chain)
	}

	// The holder is not a node: the script aborts, names it, and kills nothing.
	out, err := runStopScript(t, link, "stop_running_nodes; echo RESET")
	require.Error(t, err)
	require.Contains(t, out, hold.pid())
	require.Contains(t, out, "backup-tool")
	require.NotContains(t, out, "RESET")
	require.False(t, hold.exited(), "a plain holder must not be killed")
	require.False(t, away.exited())
	_, statErr := os.Stat(lock)
	require.NoError(t, statErr, "the data directory must stay")

	// Once the holder is gone, the reset proceeds.
	require.NoError(t, hold.cmd.Process.Kill())
	require.Eventually(t, hold.exited, 5*time.Second, 50*time.Millisecond)

	// An identified node that holds the files is stopped as a node, and the
	// script finishes. `bash -s` reads its script from stdin, so its command
	// line reads `nibiru -s -- start --home H`.
	bashPath, err := exec.LookPath("bash")
	require.NoError(t, err)
	bin := filepath.Join(t.TempDir(), "nibiru")
	require.NoError(t, os.Symlink(bashPath, bin))
	cmd := exec.Command(bin, "-s", "--", "start", "--home", home)
	stdin, err := cmd.StdinPipe()
	require.NoError(t, err)
	t.Cleanup(func() { _ = stdin.Close() })
	require.NoError(t, cmd.Start())
	node := fakeNode{cmd: cmd, done: make(chan struct{})}
	go func() { _ = cmd.Wait(); close(node.done) }()
	t.Cleanup(func() { _ = cmd.Process.Kill() })
	_, err = stdin.Write([]byte("exec 3<'" + lock + "'\nread -r _\n"))
	require.NoError(t, err)
	waitForOpenFile(t, node, lock)

	out, err = runStopScript(t, home, "open_file_pids")
	require.NoError(t, err, out)
	require.Equal(t, []string{node.pid()}, strings.Fields(out))

	out, err = runStopScript(t, home, "stop_running_nodes; echo RESET")
	require.NoError(t, err, out)
	require.Contains(t, out, "RESET")
	require.True(t, node.exited())
	require.False(t, away.exited())
}
