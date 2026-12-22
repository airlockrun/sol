// Command toolserver runs Sol's tools in a container, serving requests via WebSocket.
// This is the entrypoint for the airlock-toolserver container image.
package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/airlockrun/goai/tool"
	"github.com/airlockrun/sol/executor"
	"github.com/airlockrun/sol/tools"
)

func main() {
	addr := flag.String("addr", ":8080", "listen address")
	spaceDir := flag.String("space-dir", "/home/agent/space", "space directory (overlayfs merged mount)")
	homeDir := flag.String("home-dir", "", "set HOME environment variable to this path")
	skillsDir := flag.String("skills-dir", "", "comma-separated extra skill roots (each scanned for skills/**/SKILL.md); overrides the SKILLS_DIRS env var")
	capabilities := flag.Bool("capabilities", false, "print executable transport capabilities and exit")
	flag.Parse()
	if *capabilities {
		fmt.Println(executor.CommandResultsCapability)
		fmt.Println(executor.AttachmentMaterializationCapability)
		fmt.Println(executor.CallQuestionAnswersCapability)
		fmt.Println(executor.ControllerDrainCapability)
		fmt.Println(executor.SignedControllerCapability)
		fmt.Println(executor.GitSnapshotCapability)
		fmt.Println(executor.WorkspaceBootstrapCapability)
		if runtime.GOOS == "linux" {
			fmt.Println(executor.WorkspaceFileReadCapability)
		}
		return
	}

	// Set HOME if specified (container bind-mounts a per-run home directory)
	if *homeDir != "" {
		os.Setenv("HOME", *homeDir)
	}

	// Read and delete the space token file (written by DockerManager before start).
	// Token is used to authenticate incoming WebSocket connections.
	spaceToken := readAndDeleteToken(*homeDir)

	// Working directory is the space dir itself (overlayfs merged view)
	workDir := *spaceDir

	// Register additional skill roots before building the tool set: the skill
	// tool's description/schema snapshot the catalogue at construction, so the
	// dirs must be set first. --skills-dir (comma-separated) overrides the
	// SKILLS_DIRS env (OS path-list separated).
	var skillDirs []string
	if *skillsDir != "" {
		for _, d := range strings.Split(*skillsDir, ",") {
			if d = strings.TrimSpace(d); d != "" {
				skillDirs = append(skillDirs, d)
			}
		}
	} else if env := os.Getenv("SKILLS_DIRS"); env != "" {
		skillDirs = filepath.SplitList(env)
	}
	tools.SetSkillScanDirs(skillDirs)

	// Start with all tools — airlock sends set_active_tools to filter
	toolSet := tools.CreateAllTools(workDir)

	// Create local executor with workdir context injection
	localExec := tool.NewLocalExecutor(toolSet, nil)
	wrappedExec := &workDirExecutor{
		inner:   localExec,
		workDir: workDir,
	}

	// Create and start ToolServer
	var server *executor.ToolServer
	var snapshots *executor.GitSnapshotExecutor
	controllerConfigJSON := os.Getenv("SOL_CONTROLLER_CONFIG")
	_ = os.Unsetenv("SOL_CONTROLLER_CONFIG")
	var controllerConfig executor.ControllerServerConfig
	if controllerConfigJSON != "" {
		if err := json.Unmarshal([]byte(controllerConfigJSON), &controllerConfig); err != nil {
			log.Fatalf("controller configuration: %v", err)
		}
		authority, err := executor.NewSignedControllerAuthority(controllerConfig)
		if err != nil {
			log.Fatal(err)
		}
		snapshots = executor.NewGitSnapshotExecutor(wrappedExec, workDir, "/tmp/sol-snapshots")
		server = executor.NewControlledToolServer(snapshots, controllerConfig.ResourceID, controllerConfig.Incarnation, authority)
		if controllerConfig.BootstrapSHA256 != "" {
			if filepath.Base(workDir) != "workspace" {
				log.Fatal("bootstrap working directory must be named workspace")
			}
			server.EnableWorkspaceBootstrap(executor.NewWorkspaceBootstrap(filepath.Dir(workDir), controllerConfig.BootstrapSHA256, controllerConfig.BootstrapCommand))
		}
	} else {
		server = executor.NewToolServer(wrappedExec)
	}

	// Mux with health endpoint
	mux := http.NewServeMux()
	mux.Handle("/ws", requireBearerToken(spaceToken, server.Handler()))
	if controllerConfigJSON != "" {
		protect := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+controllerConfig.ArtifactToken)) != 1 {
					http.Error(w, "unauthorized", http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r)
			})
		}
		mux.Handle("/controller/identity", protect(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(server.ControllerIdentity())
		})))
		mux.Handle("/controller/status", server.ControllerStatusHandler())
		mux.Handle(executor.WorkspaceFileReadRoute, server.WorkspaceFileReadHandler(workDir))
		mux.Handle("/snapshots/", protect(snapshots.ArtifactHandler()))
		if controllerConfig.BootstrapSHA256 != "" {
			mux.Handle("/bootstrap", server.WorkspaceBootstrapHandler())
		}
	}
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	srv := &http.Server{
		Addr:    *addr,
		Handler: mux,
	}

	// Graceful shutdown on SIGTERM
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	go func() {
		fmt.Printf("toolserver listening on %s (workdir=%s)\n", *addr, workDir)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("server: %v", err)
		}
	}()

	<-ctx.Done()
	log.Println("shutting down...")

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if controllerConfigJSON != "" {
		if err := server.ShutdownControllers(shutdownCtx); err != nil {
			log.Printf("controller shutdown incomplete: %v", err)
		}
	}
	srv.Shutdown(shutdownCtx)
}

// readAndDeleteToken reads $HOME/.space-token and deletes it.
// Returns empty string if the file doesn't exist (dev mode / no auth).
func readAndDeleteToken(homeDir string) string {
	if homeDir == "" {
		return ""
	}
	tokenPath := filepath.Join(homeDir, ".space-token")
	data, err := os.ReadFile(tokenPath)
	if err != nil {
		return ""
	}
	os.Remove(tokenPath)
	return strings.TrimSpace(string(data))
}

// requireBearerToken wraps an http.Handler and validates the Authorization header.
// If token is empty, auth is disabled (dev mode).
func requireBearerToken(token string, next http.Handler) http.Handler {
	if token == "" {
		return next
	}
	expected := "Bearer " + token
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != expected {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// workDirExecutor wraps a tool.Executor and injects WorkDir into every request.
type workDirExecutor struct {
	inner   tool.Executor
	workDir string
}

func (e *workDirExecutor) Execute(ctx context.Context, req tool.Request) (tool.Response, error) {
	req.WorkDir = e.workDir
	return e.inner.Execute(ctx, req)
}

func (e *workDirExecutor) Tools() []tool.Info {
	return e.inner.Tools()
}
