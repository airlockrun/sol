package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/bus"
)

func TestCommandControlChild(t *testing.T) {
	id := os.Getenv("SOL_TEST_CONTROL_ID")
	if id == "" {
		return
	}
	awaitTestChildGo(t)
	conn, err := net.DialTimeout("unix", os.Getenv("SOL_COMMAND_CONTROL_SOCKET"), time.Second)
	if err != nil {
		os.Exit(2)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(3 * time.Second))
	if err := json.NewEncoder(conn).Encode(map[string]string{"id": id}); err != nil {
		os.Exit(3)
	}
	var ack map[string]bool
	_ = json.NewDecoder(conn).Decode(&ack)
}

func runCommandControlFixture(t *testing.T, dir string, input []byte, listener net.Listener) (tool.Response, time.Duration) {
	t.Helper()
	pm := bus.NewPermissionManager(bus.New())
	pm.AddRule(bus.PermissionRule{Permission: "*", Pattern: "*", Action: "allow"})
	ctx, cancel := context.WithCancel(bus.WithPermissionManager(t.Context(), pm))
	defer cancel()
	executor := tool.NewLocalExecutor(tool.Set{"bash": Bash(dir)}, nil)
	type outcome struct {
		response tool.Response
		err      error
	}
	done := make(chan outcome, 1)
	go func() {
		response, err := executor.Execute(ctx, tool.Request{ToolName: "bash", Input: input})
		done <- outcome{response: response, err: err}
	}()
	waited := false
	defer func() {
		cancel()
		if !waited {
			// Bash cancellation kills its process group and waits for reaping;
			// its existing WaitDelay bounds inherited-pipe cleanup.
			result := <-done
			t.Logf("command reaped during cleanup: metadata=%v error=%v", result.response.Metadata, result.err)
		}
	}()
	startup, stopStartup := context.WithTimeout(ctx, testChildStartupTimeout)
	defer stopStartup()
	var child testChildReadiness
	select {
	case child = <-acceptTestChild(startup, listener):
		if child.err != nil {
			if startup.Err() != nil {
				t.Fatalf("command child startup deadline: %v", startup.Err())
			}
			t.Fatal(child.err)
		}
	case result := <-done:
		waited = true
		t.Fatalf("command exited before child readiness: metadata=%v error=%v", result.response.Metadata, result.err)
	case <-startup.Done():
		t.Fatalf("command child startup deadline: %v", startup.Err())
	}
	defer child.conn.Close()
	started := time.Now()
	operation := time.NewTimer(5 * time.Second)
	defer operation.Stop()
	if err := child.conn.SetWriteDeadline(started.Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, err := child.conn.Write([]byte{'G'}); err != nil {
		t.Fatal(err)
	}
	select {
	case result := <-done:
		waited = true
		if result.err != nil {
			t.Fatal(result.err)
		}
		return result.response, time.Since(started)
	case <-operation.C:
		t.Fatal("command control did not terminate within its five-second operation deadline")
	}
	return tool.Response{}, 0
}

func TestBashCommandControlVerifiesBeforeGroupTermination(t *testing.T) {
	for _, valid := range []bool{false, true} {
		t.Run(fmt.Sprint(valid), func(t *testing.T) {
			id := "11111111-1111-4111-8111-111111111111"
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer host-proof" || r.Method != "POST" || r.URL.Path != "/"+id+"/verify" {
					t.Error("invalid verification request")
					w.WriteHeader(403)
					return
				}
				if valid {
					w.WriteHeader(204)
				} else {
					w.WriteHeader(403)
				}
			}))
			defer server.Close()
			dir := t.TempDir()
			tail := filepath.Join(dir, "tail")
			listener := listenTestChild(t)
			command := fmt.Sprintf("%s=%q SOL_TEST_CONTROL_ID=%q %q -test.run=^TestCommandControlChild$ || exit; ", testChildReadyAddress, listener.Addr().String(), id, os.Args[0])
			command += "sleep 30; "
			command += fmt.Sprintf("printf tail > %q", tail)
			input, _ := json.Marshal(struct {
				BashInput
				Control CommandControl `json:"_command_control"`
			}{BashInput{Command: command, Description: "Supervisor fixture", Timeout: 10000, Workdir: dir}, CommandControl{VerifyURL: server.URL, Bearer: "host-proof"}})
			result, elapsed := runCommandControlFixture(t, dir, input, listener)
			if valid {
				if elapsed > 5*time.Second || result.Metadata["commandSignal"] != id {
					t.Fatal("verified command was not stopped promptly", result.Metadata)
				}
				if _, err := os.Stat(tail); !os.IsNotExist(err) {
					t.Fatal("remaining shell executed")
				}
			} else {
				if result.Metadata["commandSignal"] != nil || result.Metadata["commandControlError"] != "verification_http_403" {
					t.Fatal("unverified signal accepted")
				}
				if _, err := os.Stat(tail); !os.IsNotExist(err) {
					t.Fatal("shell continued after rejected verification", err)
				}
			}
		})
	}
}

func TestBashCommandControlPreservesProcessEnvironment(t *testing.T) {
	t.Setenv("SOL_TEST_INHERITED", "inherited")
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			ctx := context.Background()
			want := "inherited"
			if explicit {
				ctx = WithProcessEnvironment(ctx, []string{"PATH=/usr/bin:/bin"})
				want = "unset"
			}
			pm := bus.NewPermissionManager(bus.New())
			pm.AddRule(bus.PermissionRule{Permission: "*", Pattern: "*", Action: "allow"})
			input, _ := json.Marshal(struct {
				BashInput
				Control CommandControl `json:"_command_control"`
			}{BashInput{Command: `test "${SOL_TEST_INHERITED-unset}" = ` + want, Description: "Environment fixture", Timeout: 1000}, CommandControl{VerifyURL: "http://127.0.0.1:1", Bearer: "host-proof"}})
			executor := tool.NewLocalExecutor(tool.Set{"bash": Bash(t.TempDir())}, nil)
			result, err := executor.Execute(bus.WithPermissionManager(ctx, pm), tool.Request{ToolName: "bash", Input: input})
			if err != nil || result.Metadata["exitCode"] != 0 {
				t.Fatal("supervisor changed process environment", result.Metadata, err)
			}
		})
	}
}

func TestBashCommandControlTransportFailureStopsWithoutApproval(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.Close()
	dir := t.TempDir()
	tail := filepath.Join(dir, "tail")
	listener := listenTestChild(t)
	command := fmt.Sprintf("%s=%q SOL_TEST_CONTROL_ID=11111111-1111-4111-8111-111111111111 %q -test.run=^TestCommandControlChild$ || exit; sleep 30; printf tail > %q", testChildReadyAddress, listener.Addr().String(), os.Args[0], tail)
	input, _ := json.Marshal(struct {
		BashInput
		Control CommandControl `json:"_command_control"`
	}{BashInput{Command: command, Description: "Unavailable verifier", Timeout: 10000}, CommandControl{VerifyURL: server.URL, Bearer: "secret-host-proof"}})
	result, elapsed := runCommandControlFixture(t, dir, input, listener)
	if elapsed > 5*time.Second || result.Metadata["commandControlError"] != "verification_transport" || result.Metadata["commandSignal"] != nil {
		t.Fatalf("transport failure not reported without approval: %+v", result.Metadata)
	}
	if _, err := os.Stat(tail); !os.IsNotExist(err) {
		t.Fatal("shell continued after verifier failure")
	}
}
