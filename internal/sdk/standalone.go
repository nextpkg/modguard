package sdk

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"golang.org/x/mod/modfile"

	"github.com/nextpkg/modguard/internal/staging"
)

type hostLockFiles struct {
	modRaw  []byte
	modTime time.Time
	sumRaw  []byte
	sumTime time.Time
}

func readHostLockFiles(root string) (hostLockFiles, error) {
	modPath := filepath.Join(root, "go.mod")
	modRaw, err := os.ReadFile(modPath)
	if err != nil {
		return hostLockFiles{}, err
	}
	var modTime time.Time
	if info, err := os.Stat(modPath); err == nil {
		modTime = info.ModTime()
	}
	sumPath := filepath.Join(root, "go.sum")
	sumRaw, err := os.ReadFile(sumPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return hostLockFiles{}, err
	}
	var sumTime time.Time
	if len(sumRaw) != 0 {
		if info, err := os.Stat(sumPath); err == nil {
			sumTime = info.ModTime()
		}
	}
	return hostLockFiles{
		modRaw:  modRaw,
		modTime: modTime,
		sumRaw:  sumRaw,
		sumTime: sumTime,
	}, nil
}

// Run each SDK with only its own sources and the external module versions used
// by its packages and tests. A local replace or workspace cannot supply code.
func checkStandaloneSDKs(dir string, host sdkModule, noTestCache bool, jobs int, stdout io.Writer) error {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return err
	}
	dir, err = filepath.EvalSymlinks(dir)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var sdkNames []string
	for _, entry := range entries {
		if !entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		sdkNames = append(sdkNames, entry.Name())
	}
	if len(sdkNames) == 0 {
		return nil
	}

	hostFiles, err := readHostLockFiles(host.root)
	if err != nil {
		return err
	}
	target, err := runGo(dir, "env", "GOOS", "GOARCH", "GOHOSTOS", "GOHOSTARCH")
	if err != nil {
		return err
	}
	platform := strings.Fields(target)
	if len(platform) != 4 {
		return fmt.Errorf("unexpected Go platform %q", target)
	}
	cross := platform[0] != platform[2] || platform[1] != platform[3]
	if cross {
		fmt.Fprintf(stdout, "modguard sdk check: %s/%s target, compile and link only (host %s/%s)\n", platform[0], platform[1], platform[2], platform[3])
	}

	repoRoot := repositoryRoot(host.root)
	workers := jobs
	if workers <= 0 {
		workers = runtime.GOMAXPROCS(0)
	}
	workers = min(len(sdkNames), max(1, workers))

	failures := make([]error, len(sdkNames))
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	for i, name := range sdkNames {
		wg.Add(1)
		go func(idx int, sdkName string) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			if err := standaloneSDK(filepath.Join(dir, sdkName), host, hostFiles, repoRoot, cross, noTestCache); err != nil {
				failures[idx] = fmt.Errorf("%s [standalone] %w", sdkName, err)
			}
		}(i, name)
	}
	wg.Wait()
	return errors.Join(failures...)
}

var sdkKeepFiles = map[string]bool{
	"go.mod": true,
	"go.sum": true,
}

func standaloneSDK(src string, host sdkModule, hostFiles hostLockFiles, repoRoot string, cross, noTestCache bool) error {
	module := host.importPath + "/" + filepath.Base(src)
	stage, err := staging.Acquire("sdk", src, repoRoot)
	if err != nil {
		return err
	}
	defer stage.Close()

	dest := filepath.Join(stage.Path, "sdk")
	if err := staging.SyncTree(src, dest, staging.SyncOptions{Keep: sdkKeepFiles}); err != nil {
		return err
	}
	// Preserve the shared lockfile exactly. Give the copied directory its
	// original import path, without adding a dependency on the host checkout.
	manifest, err := modfile.Parse("go.mod", hostFiles.modRaw, nil)
	if err != nil {
		return err
	}
	if err := manifest.AddModuleStmt(module); err != nil {
		return err
	}
	for _, r := range manifest.Replace {
		if r.New.Version == "" {
			return fmt.Errorf("shared go.mod depends on local replacement %s", r.New.Path)
		}
	}
	lock, err := manifest.Format()
	if err != nil {
		return err
	}
	if err := staging.WriteFileIfChanged(filepath.Join(dest, "go.mod"), lock, 0600, hostFiles.modTime); err != nil {
		return err
	}
	if len(hostFiles.sumRaw) != 0 {
		if err := staging.WriteFileIfChanged(filepath.Join(dest, "go.sum"), hostFiles.sumRaw, 0600, hostFiles.sumTime); err != nil {
			return err
		}
	} else {
		_ = os.Remove(filepath.Join(dest, "go.sum"))
	}

	consumer := filepath.Join(stage.Path, "consumer")
	if err := os.MkdirAll(consumer, 0700); err != nil {
		return err
	}
	if err := cleanConsumerDir(consumer); err != nil {
		return err
	}
	probePath := filepath.Join(dest, "testdata", "consumer_test.go")
	probe, err := os.ReadFile(probePath)
	if err != nil {
		return err
	}
	var probeTime time.Time
	if info, err := os.Stat(probePath); err == nil {
		probeTime = info.ModTime()
	}
	if err := staging.WriteFileIfChanged(filepath.Join(consumer, "consumer_test.go"), probe, 0600, probeTime); err != nil {
		return err
	}
	var caller modfile.File
	if err := caller.AddModuleStmt("example.invalid/sdk-consumer"); err != nil {
		return err
	}
	goVersion := "1.16"
	if manifest.Go != nil {
		goVersion = manifest.Go.Version
	}
	if err := caller.AddGoStmt(goVersion); err != nil {
		return err
	}
	if err := caller.AddRequire(module, "v0.0.0"); err != nil {
		return err
	}
	if err := caller.AddReplace(module, "", "../sdk", ""); err != nil {
		return err
	}
	callerMod, err := caller.Format()
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(consumer, "go.mod"), callerMod, 0600); err != nil {
		return err
	}
	if len(hostFiles.sumRaw) != 0 {
		if err := staging.WriteFileIfChanged(filepath.Join(consumer, "go.sum"), hostFiles.sumRaw, 0600, hostFiles.sumTime); err != nil {
			return err
		}
	} else {
		_ = os.Remove(filepath.Join(consumer, "go.sum"))
	}

	sdkArgs := []string{"test", "-trimpath", "-mod=readonly"}
	if noTestCache {
		sdkArgs = append(sdkArgs, "-count=1")
	}
	if cross {
		sdkArgs = append(sdkArgs, "-c", "-o", os.DevNull)
	}
	if _, err = runGo(dest, append(sdkArgs, "./...")...); err != nil {
		return err
	}

	if cross {
		// Resolve only the consumer build, including its tests. Tidy would also
		// resolve the tests of third-party suppliers outside the consumer build.
		if _, err := runGo(consumer, "list", "-mod=mod", "-deps", "-test", "."); err != nil {
			return err
		}
		_, err := runGo(consumer, append(sdkArgs, ".")...)
		return err
	}

	evidence := filepath.Join(stage.Path, "operations")
	if err := os.RemoveAll(evidence); err != nil {
		return err
	}
	if err := os.MkdirAll(evidence, 0700); err != nil {
		return err
	}
	profile := filepath.Join(stage.Path, "consumer.cover")
	_ = os.Remove(profile)

	if err := instrumentConsumer(consumer, module, evidence); err != nil {
		return err
	}
	// Always pass -count=1 to the instrumented consumer coverage test so
	// runtime operation evidence and coverage profiles are freshly generated.
	consumerArgs := []string{
		"test", "-trimpath", "-mod=readonly", "-count=1",
		"-json", "-coverpkg=" + module + "/...", "-coverprofile=" + profile, ".",
	}
	output, err := runGo(consumer, consumerArgs...)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(strings.NewReader(output))
	for {
		var event struct{ Action, Test string }
		if err := dec.Decode(&event); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("external consumer ran no passing tests")
			}
			return err
		}
		if event.Action == "pass" && event.Test != "" {
			return checkConsumerCoverage(dest, module, profile, evidence)
		}
	}
}

func cleanConsumerDir(consumer string) error {
	entries, err := os.ReadDir(consumer)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		switch entry.Name() {
		case "consumer_test.go", "go.mod", "go.sum":
			continue
		}
		if err := os.RemoveAll(filepath.Join(consumer, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func runGo(dir string, args ...string) (string, error) {
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "GOWORK=off")
	out, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			return "", fmt.Errorf("go %s: %w\n%s%s", args[0], err, out, exit.Stderr)
		}
		return "", err
	}
	return string(out), nil
}
