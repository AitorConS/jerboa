package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"debug/elf"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/AitorConS/jerboa/internal/api"
	"github.com/AitorConS/jerboa/internal/builder"
	"github.com/AitorConS/jerboa/internal/image"
	pkg "github.com/AitorConS/jerboa/internal/package"
	"github.com/AitorConS/jerboa/internal/preflight"
	"github.com/AitorConS/jerboa/internal/sbom"
	"github.com/spf13/cobra"
)

// buildProgramPath is the reserved tar path under which the compiled program
// binary is streamed in a build context. The daemon splits it out and places
// it at /program in the image, so it must not collide with real guest paths.
const buildProgramPath = ".jerboa-program"

// absPath resolves p to an absolute path, returning p unchanged on error.
func absPath(p string) string {
	abs, err := filepath.Abs(p)
	if err != nil {
		return p
	}
	return abs
}

func newBuildCmd(endpoint *string, verbose *bool) *cobra.Command {
	var (
		name        string
		tag         string
		memory      string
		cpus        int
		port        int
		pkgs        []string
		pkgSource   string
		lang        string
		platform    string
		entrypoint  string
		configFile  string
		noPreflight bool
		smoke       bool
		layout      string
		kernel      string
		sizeReportF string
		sbomOut     string
		allow       buildAllow
	)
	cmd := &cobra.Command{
		Use:   "build <path>",
		Short: "Build a unikernel image from a binary or source directory",
		Long: `Build a unikernel image from a static ELF binary or a source directory.

If <path> is a file, it is used directly as the binary (legacy mode).
If <path> is a directory and --lang is specified, the appropriate language
driver compiles the project first, then packages the result.
If --lang is omitted for a directory, the language is auto-detected from
project markers (go.mod, package.json, etc.).`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			buildStart := time.Now()
			sp := newSpinner(cmd.ErrOrStderr(), *verbose)

			srcPath := absPath(args[0])

			var binaryPath string
			var programPath string
			var programArgs []string
			var cfg *builder.Config
			info, err := os.Stat(srcPath)
			if err != nil {
				return fmt.Errorf("build: stat %s: %w", srcPath, err)
			}

			// Package architecture must follow the requested guest, including
			// binary builds, rather than the architecture of this CLI process.
			packageArch := pkg.ArchSlug()
			if platform != "" {
				if err := pkg.ValidatePlatform(platform); err != nil {
					return err
				}
				target, err := builder.ParsePlatform(platform)
				if err != nil {
					return err
				}
				packageArch = target.Arch
			} else if !info.IsDir() {
				if f, err := elf.Open(srcPath); err == nil {
					switch f.Machine {
					case elf.EM_X86_64:
						packageArch = "amd64"
					case elf.EM_AARCH64:
						packageArch = "arm64"
					}
					f.Close()
				}
			}
			platform = "linux/" + packageArch
			cmd.SetContext(context.WithValue(cmd.Context(), packagePlatformKey{}, packageArch))

			// Writers for build output: info messages and subprocess output.
			infoW := io.Writer(io.Discard)
			if *verbose {
				infoW = cmd.ErrOrStderr()
			}
			subW := sp.SubWriter()

			if configFile != "" && !info.IsDir() {
				return fmt.Errorf("build: -f/--file only applies when building from a source directory")
			}

			// Load unikernel.toml first: it can declare packages ([build] pkgs)
			// and the package source, so the build is reproducible without flags.
			if info.IsDir() {
				if configFile != "" {
					cfg, err = builder.LoadConfigFile(absPath(configFile))
				} else {
					cfg, err = builder.LoadConfig(srcPath)
				}
				if err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}

			// The confinement of the build steps, decided before anything
			// runs and reported on every build, not only with --verbose.
			var sandbox builder.Sandbox
			if info.IsDir() {
				sandbox, err = buildSandbox(cfg, *endpoint, buildPolicyFiles(srcPath, configFile), allow)
				if err != nil {
					return err
				}
				fmt.Fprintln(cmd.ErrOrStderr(), describeBuildSandbox(cfg, sandbox))
			}

			// Effective package list: [build] pkgs from unikernel.toml first, then
			// --pkg flags appended (deduplicated). Package source precedence:
			// explicit --pkg-source flag > [build] pkg_source > "ops" default.
			if cfg != nil {
				pkgs = mergePkgRefs(cfg.Build.Pkgs, pkgs)
				if !cmd.Flags().Changed("pkg-source") && cfg.Build.PkgSource != "" {
					pkgSource = cfg.Build.PkgSource
				}
			}
			if err := builder.ValidatePkgSource(pkgSource); err != nil {
				return fmt.Errorf("build: --pkg-source: %w", err)
			}

			// The image's run defaults: [run] memory/cpus unless an explicit
			// flag overrides them, checked before anything is resolved or built: the daemon
			// refuses to run an image whose defaults it would not accept.
			runMemory, runCPUs := memory, cpus
			if info.IsDir() && cfg != nil {
				if !cmd.Flags().Changed("memory") && cfg.Run.Memory != "" {
					runMemory = cfg.Run.Memory
				}
				if !cmd.Flags().Changed("cpus") && cfg.Run.CPUs != 0 {
					runCPUs = cfg.Run.CPUs
				}
			}
			if err := image.ValidateRunConfig(image.Config{Memory: runMemory, CPUs: runCPUs}); err != nil {
				return fmt.Errorf("build: %w (set by --memory, --cpus or [run] in %s)", err, builder.ConfigFileName)
			}
			// They are baked into the image manifest and inherited at run time
			// (see jerboa run).
			memory, cpus = runMemory, runCPUs

			var pkgFiles []pkg.File
			if len(pkgs) > 0 {
				sp.Start("Resolving packages")
				var resolved []pkg.File
				var err error
				if pkgSource == "ops" {
					resolved, err = resolveOpsPackages(cmd.Context(), pkgs)
				} else {
					resolved, err = resolvePackages(cmd.Context(), pkgs)
				}
				if err != nil {
					sp.Fail("Package resolution failed")
					return fmt.Errorf("build: %w", err)
				}
				pkgFiles = resolved
				sp.Done(fmt.Sprintf("Resolved %s", strings.Join(pkgs, ", ")))
			}

			// Seed image env vars from ops package manifests (e.g. HOME, PYTHONPATH set by eyberg/python).
			pkgEnv := make(map[string]string)
			if pkgSource == "ops" && len(pkgs) > 0 {
				for k, v := range loadOpsPackageEnvs(pkgs, packageArchFor(cmd.Context())) {
					pkgEnv[k] = v
				}
			}

			// builtBinary is set when binaryPath is a build output, written
			// where the build steps could replace it.
			var builtBinary bool
			if info.IsDir() {
				// The policy files as they were before any build step ran: a
				// step must not change them, nor create one bubblewrap could
				// not bind read-only because it did not exist yet.
				policy := snapshotBuildPolicy(sandbox, sandbox.ReadOnly)
				if cfg != nil && cfg.HasStages() {
					sp.Start("Building project")
					var cleanupBinary bool
					binaryPath, programPath, pkgFiles, cleanupBinary, err = buildStages(cmd, cfg, sandbox, srcPath, pkgFiles, platform, pkgSource, pkgs, infoW, subW)
					builtBinary = cleanupBinary
					if cleanupBinary && binaryPath != "" {
						defer func() { _ = os.Remove(binaryPath) }()
					}
					if perr := policy.check(); perr != nil {
						sp.Fail("Build failed")
						return perr
					}
					if err != nil {
						sp.Fail("Build failed")
						return err
					}
					sp.Done("Build complete")
				} else {
					sp.Start("Building project")
					var buildEntrypoint string
					var driverEnv map[string]string
					var cleanupBinary bool
					binaryPath, programPath, buildEntrypoint, programArgs, driverEnv, cleanupBinary, err = buildSingle(cmd, srcPath, cfg, sandbox, lang, platform, &pkgFiles, pkgSource, pkgs, infoW, subW)
					builtBinary = cleanupBinary
					if cleanupBinary && binaryPath != "" {
						defer func() { _ = os.Remove(binaryPath) }()
					}
					if perr := policy.check(); perr != nil {
						sp.Fail("Build failed")
						return perr
					}
					if err != nil {
						sp.Fail("Build failed")
						return err
					}
					sp.Done("Build complete")
					if buildEntrypoint != "" {
						entrypoint = buildEntrypoint
					}
					// Driver env (e.g. PYTHONPATH) overrides package manifest env for same keys.
					for k, v := range driverEnv {
						pkgEnv[k] = v
					}
				}
			} else {
				binaryPath = srcPath
			}

			if name == "" {
				name = filepath.Base(filepath.Clean(args[0]))
			}

			var diskSize string
			var runPorts []string
			if cfg != nil {
				diskSize = cfg.Build.DiskSize
				if !cmd.Flags().Changed("layout") && cfg.Build.Layout != "" {
					layout = cfg.Build.Layout
				}
				// Bake declared directories (e.g. volume mount points) into the
				// image as empty dirs. A TFS volume can only be mounted onto a
				// directory that already exists in the root image.
				for _, d := range cfg.Build.Dirs {
					guest := strings.TrimPrefix(filepath.ToSlash(filepath.Clean("/"+d)), "/")
					pkgFiles = append(pkgFiles, pkg.File{GuestPath: guest, IsDir: true})
				}

				// [env] table: user-declared environment, highest priority so it
				// overrides package/driver env for the same keys.
				for k, v := range cfg.Env {
					pkgEnv[k] = v
				}

				// [run] ports: default publish maps recorded in the manifest.
				runPorts = cfg.Run.Ports
			}

			// Build-context precedence: the project's own files shadow package
			// files at the same guest path. Resolve it here, before anything
			// looks at the list, so validation, preflight and the uploaded tar
			// all see exactly what lands in the image. Provenance is read first:
			// a package whose files end up fully shadowed still took part in the
			// build and stays recorded in the manifest.
			pkgRefs := packageReferences(pkgFiles)
			pkgFiles = pkg.ApplyContextPrecedence(pkgFiles)

			// Preflight: catch at build time what would otherwise be a cryptic
			// boot failure inside the guest (dynamic binary without its loader,
			// missing shared libraries, absent entrypoint script...).
			if _, err := pkg.ValidateImage(binaryPath, programPath, pkgFiles, "linux/"+packageArchFor(cmd.Context())); err != nil {
				return fmt.Errorf("build: %w", err)
			}
			if !noPreflight {
				findings := preflight.CheckImagePlatform(binaryPath, pkgFiles, entrypoint, programPath, "linux/"+packageArchFor(cmd.Context()))
				if len(findings) > 0 {
					fmt.Fprintf(cmd.ErrOrStderr(), "Preflight found problems with the image contents:\n%s", preflight.Format(findings))
				}
				if preflight.HasErrors(findings) {
					return fmt.Errorf("build: preflight failed (the image would not boot); fix the findings above or rerun with --no-preflight to skip the check")
				}
			}

			if !cmd.Flags().Changed("kernel") && windowsNativeDaemon() {
				// The C kernel does not boot on the Windows Hypervisor
				// Platform: the only image this daemon can run is one for
				// the jerboa kernel.
				kernel = image.KernelJerboa
			}
			imageLayout, err := buildLayout(kernel, layout, cmd.Flags().Changed("layout"), packageArchFor(cmd.Context()))
			if err != nil {
				return fmt.Errorf("build: %w", err)
			}
			if sizeReportF != "" {
				if sizeReportF != "text" && sizeReportF != "json" {
					return fmt.Errorf("build: --size-report must be text or json")
				}
				report, err := buildSizeReport(binaryPath, programPath, pkgFiles)
				if err != nil {
					return fmt.Errorf("build: %w", err)
				}
				// JSON goes to stdout for tooling; the table is a diagnostic.
				out := cmd.ErrOrStderr()
				if sizeReportF == "json" {
					out = cmd.OutOrStdout()
				}
				if err := writeSizeReport(out, report, sizeReportF); err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}

			sourceDir := ""
			if info.IsDir() {
				sourceDir = srcPath
			}
			bom, err := sbom.Generate(sbom.Input{
				Platform:    "linux/" + packageArchFor(cmd.Context()),
				Program:     binaryPath,
				ProgramPath: programPath,
				Files:       pkgFiles,
				Packages:    pkgRefs,
				SourceDir:   sourceDir,
				Tool:        version,
				Created:     sourceDateEpoch(),
			})
			if err != nil {
				return fmt.Errorf("build: %w", err)
			}
			if sbomOut != "" {
				if err := writeSBOM(sbomOut, bom); err != nil {
					return fmt.Errorf("build: %w", err)
				}
			}
			if err := sbom.Check(bom); err != nil {
				// Too large to keep with the image; the build goes on without it.
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: the image's SBOM is not stored with it: %v\n", err)
				bom = nil
			}

			sp.Start("Assembling image on daemon")
			client, err := api.Dial(*endpoint)
			if err != nil {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("build: connect to daemon: %w", err)
			}
			defer func() { _ = client.Close() }()

			program := pkg.File{HostPath: binaryPath}
			if builtBinary {
				// What the build produced, as it is now: the context streams
				// it only if it is still this file.
				walked, err := os.Lstat(binaryPath)
				if err != nil {
					sp.Fail("Image assembly failed")
					return fmt.Errorf("build: %w", err)
				}
				if !walked.Mode().IsRegular() {
					sp.Fail("Image assembly failed")
					return fmt.Errorf("build: the build output %s is not a regular file: did a build step replace it?", binaryPath)
				}
				program.Walked = walked
			}
			pr := buildContextReader(program, programPath, pkgFiles)
			defer func() { _ = pr.Close() }()
			res, err := client.ImageBuild(cmd.Context(), api.BuildParams{
				Name:     name,
				Platform: "linux/" + packageArchFor(cmd.Context()), Packages: pkgRefs,
				Tag:         tag,
				Program:     buildProgramPath,
				ProgramPath: programPath,
				Memory:      memory,
				CPUs:        cpus,
				Entrypoint:  entrypoint,
				Args:        programArgs,
				Env:         pkgEnv,
				Port:        port,
				Ports:       runPorts,
				DiskSize:    diskSize,
				Layout:      imageLayout,
				Kernel:      kernel,
				Created:     sourceDateEpoch(),
				SBOM:        bom,
			}, pr)
			if err != nil {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("build: %w", err)
			}

			if res.Kernel != kernel {
				sp.Fail("Image assembly failed")
				return fmt.Errorf("build: the daemon built %s:%s for the C kernel: it predates the jerboa kernel; update jerboad and build again", res.Name, res.Tag)
			}

			elapsed := time.Since(buildStart)
			sizeStr := formatSize(res.DiskSize)
			sp.Done(fmt.Sprintf("%s:%s  ·  %s  ·  built in %s", res.Name, res.Tag, sizeStr, formatDuration(elapsed)))
			for _, w := range res.Warnings {
				fmt.Fprintf(cmd.ErrOrStderr(), "warning: %s\n", w)
			}

			// With --size-report=json, stdout carries only the JSON report.
			summaryOut := cmd.OutOrStdout()
			if sizeReportF == "json" {
				summaryOut = cmd.ErrOrStderr()
			}
			fmt.Fprintf(summaryOut, "%s  %s:%s  ·  %s  ·  built in %s\n",
				res.DiskDigest, res.Name, res.Tag, sizeStr, formatDuration(elapsed))

			// --smoke: boot the image once against the daemon to prove it starts,
			// then tear the test VM down. Catches what static preflight cannot
			// (runtime config errors, fork/exec attempts, OOM at startup).
			if smoke {
				if err := runSmokeTest(cmd, client, res.Name+":"+res.Tag); err != nil {
					return err
				}
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "image name (default: binary filename)")
	cmd.Flags().StringVar(&tag, "tag", "latest", "image tag")
	cmd.Flags().StringVar(&memory, "memory", "256M", "default VM memory")
	cmd.Flags().IntVar(&cpus, "cpus", 1, "default VM CPU count")
	cmd.Flags().StringArrayVar(&pkgs, "pkg", nil, "include package in image (e.g. eyberg/postgresql:11.3.0, node:20) (repeatable; appended to [build] pkgs from unikernel.toml)")
	cmd.Flags().StringVar(&pkgSource, "pkg-source", "ops", "package source: \"ops\" (nanovms/ops ecosystem, default) or \"jerboa\" (first-party index)")
	cmd.Flags().StringVar(&lang, "lang", "", "build from source directory with language driver (go, node, python, rust, raw)")
	cmd.Flags().StringVar(&platform, "platform", "", "target platform for cross-compilation (e.g. linux/amd64, linux/arm64)")
	cmd.Flags().StringVar(&sizeReportF, "size-report", "", "print what the image contains, grouped by program, package, npm module, Python distribution and top-level path: text or json")
	cmd.Flags().Lookup("size-report").NoOptDefVal = "text"
	cmd.Flags().StringVar(&sbomOut, "sbom", "", "also write the image's CycloneDX SBOM to this file (it is always stored with the image: see jerboa images sbom)")
	cmd.Flags().StringVar(&kernel, "kernel", "", "the kernel the image is for: jerboa, the Rust kernel (an image made with burrow, run on Spark), or none for the C kernel (default: the C kernel; jerboa on native Windows, where the C kernel does not boot)")
	cmd.Flags().StringVar(&layout, "layout", "", "disk image layout: compact (no boot code; the hypervisor loads the kernel) or standard (BIOS boot code, for x86 emulation and QEMU without KVM); default compact, standard for x86 images built on macOS")
	cmd.Flags().IntVar(&port, "port", 0, "declared service port; enables network in the image manifest (required for HTTP servers)")
	cmd.Flags().StringVarP(&configFile, "file", "f", "", "path to the unikernel.toml to use (default: <path>/unikernel.toml)")
	cmd.Flags().BoolVar(&noPreflight, "no-preflight", false, "skip optional CLI preflight diagnostics (ELF/platform and final guest validation remain mandatory)")
	cmd.Flags().BoolVar(&smoke, "smoke", false, "boot the image once after building to verify it starts (stops and removes the test VM afterwards)")
	cmd.Flags().BoolVar(&allow.unsandboxed, "allow-unsandboxed", false, "honor [build] sandbox = false from unikernel.toml: run the project's build steps directly on this machine, unconfined")
	cmd.Flags().BoolVar(&allow.network, "allow-build-network", false, "honor [build] network = true from unikernel.toml: let the project's [build] run commands reach the network")
	return cmd
}

// writeSBOM writes an SBOM to file, indented for reading.
func writeSBOM(file string, bom []byte) error {
	var out bytes.Buffer
	if err := json.Indent(&out, bom, "", "  "); err != nil {
		return fmt.Errorf("write sbom: %w", err)
	}
	out.WriteByte('\n')
	if err := os.WriteFile(file, out.Bytes(), 0o644); err != nil {
		return fmt.Errorf("write sbom: %w", err)
	}
	return nil
}

// runBuildCommand executes a single shell command string in dir, writing output to w.
// Uses sh -c on Unix and cmd /c on Windows so arbitrary shell syntax works. The
// command runs in sb, with network access only when network is set.
func runBuildCommand(ctx context.Context, sb builder.Sandbox, network bool, dir, command string, w io.Writer) error {
	name, args := "sh", []string{"-c", command}
	if runtime.GOOS == "windows" {
		name, args = "cmd", []string{"/c", command}
	}
	cmd, done, err := sb.Command(ctx, builder.Step{Dir: dir, Network: network}, name, args...)
	if err != nil {
		return fmt.Errorf("run command: %w", err)
	}
	defer done()
	cmd.Stdout = w
	cmd.Stderr = w
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("run command: %w", err)
	}
	return nil
}

// buildSingle handles a single-language build (no stages).
// Returns (binaryPath, programPath, entrypoint, args, env, cleanupBinary, error).
// programPath is the in-image guest path to run the binary from: the resolved
// program for lang="raw" and the runtime's package path for interpreted
// languages; empty runs flat at /program. entrypoint is non-empty for interpreted
// languages (e.g. "hi.js" for Node). args holds additional argv elements for
// lang="raw" builds (from [program].args). env holds runtime environment
// variables the driver requires (e.g. PYTHONPATH when pip installed packages).
// cleanupBinary is true only when binaryPath is a temporary build artifact the
// caller owns and must delete; it is false when binaryPath points into the
// package store (raw/interpreted runtimes), which must never be removed.
func buildSingle(cmd *cobra.Command, srcPath string, cfg *builder.Config, sandbox builder.Sandbox, langFlag string, platformFlag string, pkgFiles *[]pkg.File, pkgSource string, userPkgs []string, infoW io.Writer, subW io.Writer) (string, string, string, []string, map[string]string, bool, error) {
	var langHint builder.Lang
	var err error
	switch {
	case langFlag != "":
		langHint, err = builder.ParseLang(langFlag)
		if err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
		}
	case cfg != nil && cfg.LangHint() != builder.LangUnknown:
		langHint = cfg.LangHint()
		fmt.Fprintf(infoW, "using language from %s: %s\n", builder.ConfigFileName, langHint)
	}

	var buildPlatform builder.Platform
	if platformFlag != "" {
		buildPlatform, err = builder.ParsePlatform(platformFlag)
		if err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
		}
	}

	detected, err := builder.DetectLanguage(srcPath, langHint)
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
	}
	driver, err := builder.GetDriver(detected)
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
	}
	fmt.Fprintf(infoW, "detected language: %s\n", detected)

	var cfgEntrypoint string
	var buildArgs []string
	var buildRun []string
	var includePatterns []string
	var installScripts bool
	if cfg != nil {
		installScripts = cfg.Build.InstallScripts
		cfgEntrypoint = cfg.Build.Entrypoint
		buildArgs = cfg.Build.Args
		buildRun = cfg.Build.Run
		includePatterns = cfg.Build.Include
	}
	include, err := builder.NewIncludeMatcher(includePatterns)
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
	}

	// Execute user-defined build commands (unikernel.toml [build] run = [...]).
	// These run before the driver packages the project — equivalent to RUN in a Dockerfile.
	// buildSandbox has checked that the operator allows the network.
	network := buildRunNetwork(cfg, sandbox)
	if len(buildRun) > 0 && !network && !sandbox.Off {
		fmt.Fprintln(infoW, "build commands run without network access; set [build] network = true and pass --allow-build-network to allow it")
	}
	for _, command := range buildRun {
		fmt.Fprintf(infoW, "$ %s\n", command)
		if err := runBuildCommand(cmd.Context(), sandbox, network, srcPath, command, subW); err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: run %q: %w", command, err)
		}
	}

	result, err := driver.Build(cmd.Context(), srcPath, builder.Options{
		Entrypoint:     cfgEntrypoint,
		BuildArgs:      buildArgs,
		Platform:       buildPlatform,
		Output:         subW,
		InstallScripts: installScripts,
		Sandbox:        sandbox,
	})
	if err != nil {
		return "", "", "", nil, nil, false, fmt.Errorf("build %s: %w", detected, err)
	}

	switch {
	case result.BinaryPath != "":
		// Compiled languages (go/rust) produce a temporary binary the caller owns.
		return result.BinaryPath, "", "", nil, nil, true, nil
	case result.SourceDir != "":
		var runtimeBinary string
		var programPath string
		var programArgs []string
		env := make(map[string]string)

		if detected == builder.LangRaw {
			progPath := ""
			var progArgs []string
			if cfg != nil {
				progPath = cfg.Program.Path
				progArgs = cfg.Program.Args
			}
			// No [program] in unikernel.toml: fall back to the Program/Args the
			// ops package itself declares in its package.manifest, so e.g.
			// `jerboa build . --lang raw --pkg eyberg/mysql` works with zero config.
			if progPath == "" && pkgSource == "ops" && len(userPkgs) > 0 {
				progPath, progArgs = loadOpsProgramDefaults(userPkgs, packageArchFor(cmd.Context()))
				if progPath != "" {
					fmt.Fprintf(infoW, "using program from ops package manifest: %s %s\n", progPath, strings.Join(progArgs, " "))
				}
			}
			if progPath == "" {
				return "", "", "", nil, nil, false, fmt.Errorf(
					"build: raw build needs a program: add [program] path = \"...\" to %s, or use an ops --pkg whose package.manifest declares one",
					builder.ConfigFileName)
			}
			runtimeBinary, programPath, err = findProgramBinary(*pkgFiles, progPath)
			if err != nil {
				return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
			}
			programArgs = progArgs
		} else {
			autoPkgs := filterCoveredAutoPkgs(result.Packages, userPkgs)
			resolvedPkgs, err := resolveAutoPackages(cmd.Context(), autoPkgs, pkgSource)
			if err != nil {
				return "", "", "", nil, nil, false, fmt.Errorf("build: resolve packages: %w", err)
			}
			*pkgFiles = append(*pkgFiles, resolvedPkgs...)

			// Run the runtime from its package location so the image holds one
			// copy of it, not a second one at /program.
			runtimeBinary, programPath, err = findRuntimeBinary(append(resolvedPkgs, *pkgFiles...), detected)
			if err != nil {
				return "", "", "", nil, nil, false, fmt.Errorf("build: %w", err)
			}

			// Merge env from auto-resolved ops packages, then driver (driver takes priority).
			if pkgSource == "ops" && len(autoPkgs) > 0 {
				for k, v := range loadOpsPackageEnvs(autoPkgs, packageArchFor(cmd.Context())) {
					env[k] = v
				}
			}
		}

		srcFiles, err := sourceFiles(result.SourceDir, detected, include)
		if err != nil {
			return "", "", "", nil, nil, false, fmt.Errorf("build: collect source files: %w", err)
		}
		if ep := strings.TrimPrefix(path.Clean("/"+filepath.ToSlash(result.Entrypoint)), "/"); result.Entrypoint != "" && !include.Match(ep) {
			return "", "", "", nil, nil, false, fmt.Errorf("build: [build] include does not match the entrypoint %q; add it to the allowlist", ep)
		}
		*pkgFiles = append(*pkgFiles, srcFiles...)

		for k, v := range result.Env {
			env[k] = v
		}
		// runtimeBinary points into the package store (the raw program or the
		// node/python runtime); it must not be deleted after assembly.
		return runtimeBinary, programPath, result.Entrypoint, programArgs, env, false, nil
	default:
		return "", "", "", nil, nil, false, fmt.Errorf("build %s: driver returned empty result", detected)
	}
}

// stageResult holds the output of a completed build stage.
type stageResult struct {
	binaryPath  string
	programPath string
	sourceDir   string
	pkgFiles    []pkg.File
}

// copyFromGuestPath returns the in-image destination for a copy_from artifact.
// It honors an explicit dst (E2E finding F-032: dst was previously computed then
// discarded, so the artifact always landed at the source binary's basename),
// falling back to the source's basename and finally the produced binary's
// basename. The result is always a clean, slash-relative guest path.
func copyFromGuestPath(cf builder.CopyFromConfig, prevBinary string) string {
	dst := cf.Dst
	if dst == "" {
		dst = filepath.Base(cf.Src)
	}
	if dst == "" || dst == "." || dst == "/" {
		dst = filepath.Base(prevBinary)
	}
	return strings.TrimPrefix(filepath.ToSlash(dst), "/")
}

// buildAllow holds what the operator lets a project's unikernel.toml relax.
// The file comes with the project, as do the commands the sandbox confines,
// so its [build] sandbox = false and network = true take effect only when
// the operator also asks for them on the command line.
type buildAllow struct {
	unsandboxed bool // --allow-unsandboxed
	network     bool // --allow-build-network
}

// buildRunNetwork reports whether cfg's [build] run commands get the
// network: they run (a single-language build), confined, and the project
// asks for it.
func buildRunNetwork(cfg *builder.Config, sandbox builder.Sandbox) bool {
	return cfg != nil && cfg.Build.Network && len(cfg.Build.Run) > 0 && !cfg.HasStages() && !sandbox.Off
}

// buildSandbox returns the confinement for build steps, keeping them away
// from the daemon socket this command was pointed at and from changing the
// policy files. It fails when cfg relaxes the confinement in a way allow
// does not cover, naming the flag that would.
func buildSandbox(cfg *builder.Config, endpoint string, policy []string, allow buildAllow) (builder.Sandbox, error) {
	sandbox := cfg.BuildSandbox()
	if sandbox.Off && !allow.unsandboxed {
		return builder.Sandbox{}, fmt.Errorf("build: %s sets [build] sandbox = false, which runs the project's build steps directly on this machine, unconfined; rerun with --allow-unsandboxed to allow it", builder.ConfigFileName)
	}
	if buildRunNetwork(cfg, sandbox) && !allow.network {
		return builder.Sandbox{}, fmt.Errorf("build: %s sets [build] network = true, which lets the project's [build] run commands reach the network; rerun with --allow-build-network to allow it", builder.ConfigFileName)
	}
	path, ok := strings.CutPrefix(endpoint, "unix://")
	if (ok || !strings.Contains(endpoint, "://")) && path != "" {
		sandbox.Sockets = []string{path}
	}
	sandbox.ReadOnly = policy
	return sandbox, nil
}

// buildPolicyFiles returns the files that set how a build of srcPath is
// confined and what goes into its image: its unikernel.toml (and the one -f
// names) and its .unignore.
func buildPolicyFiles(srcPath, configFile string) []string {
	files := []string{
		filepath.Join(srcPath, builder.ConfigFileName),
		filepath.Join(srcPath, builder.UnignoreFile),
	}
	if configFile != "" {
		files = append(files, absPath(configFile))
	}
	return files
}

// buildPolicySnapshot records the policy files of a build: whether each
// existed, and the digest of its content.
type buildPolicySnapshot map[string]buildPolicyState

type buildPolicyState struct {
	exists bool
	digest [sha256.Size]byte
}

// snapshotBuildPolicy records files before the build steps run. Unconfined
// steps (--allow-unsandboxed) may change anything; nothing is recorded.
func snapshotBuildPolicy(sandbox builder.Sandbox, files []string) buildPolicySnapshot {
	if sandbox.Off {
		return nil
	}
	s := buildPolicySnapshot{}
	for _, f := range files {
		s[f] = readBuildPolicyState(f)
	}
	return s
}

// readBuildPolicyState reads what is at path now. An entry that is not a
// regular file (a link a step left, say) has the digest of its kind and
// link target, so it never matches a file's.
func readBuildPolicyState(path string) buildPolicyState {
	fi, err := os.Lstat(path)
	if err != nil {
		return buildPolicyState{}
	}
	if !fi.Mode().IsRegular() {
		target, _ := os.Readlink(path)
		return buildPolicyState{exists: true, digest: sha256.Sum256([]byte("non-regular " + fi.Mode().Type().String() + " " + target))}
	}
	data, err := os.ReadFile(path) //nolint:gosec // the project's own policy file
	if err != nil {
		return buildPolicyState{exists: true}
	}
	return buildPolicyState{exists: true, digest: sha256.Sum256(data)}
}

// check fails when a build step changed a policy file since the snapshot.
// A file a step created is removed, so the next build does not read it.
func (s buildPolicySnapshot) check() error {
	var changed []string
	for _, f := range slices.Sorted(maps.Keys(s)) {
		before, now := s[f], readBuildPolicyState(f)
		if before == now {
			continue
		}
		if !before.exists && now.exists {
			_ = os.Remove(f)
			changed = append(changed, f+" (created; removed)")
			continue
		}
		changed = append(changed, f)
	}
	if len(changed) > 0 {
		return fmt.Errorf("build: a build step changed the build's policy files, which build steps may not touch: %s; check the project before building it again", strings.Join(changed, ", "))
	}
	return nil
}

// describeBuildSandbox says how the build steps of cfg run, for every build.
func describeBuildSandbox(cfg *builder.Config, sandbox builder.Sandbox) string {
	d := sandbox.Describe()
	if buildRunNetwork(cfg, sandbox) {
		d += "; [build] run commands may reach the network"
	}
	return d
}

// buildStages processes multi-stage builds from unikernel.toml.
// Each stage is built independently. CopyFrom directives copy artifacts
// from previous stages. The final stage's output is used as the image binary.
// It returns (binaryPath, programPath, pkgFiles, cleanupBinary, error), where
// programPath is the runtime's package path for an interpreted final stage and
// empty for a compiled one.
func buildStages(cmd *cobra.Command, cfg *builder.Config, sandbox builder.Sandbox, srcPath string, pkgFiles []pkg.File, platformFlag, pkgSource string, userPkgs []string, infoW io.Writer, subW io.Writer) (string, string, []pkg.File, bool, error) {
	stageOutputs := make(map[string]*stageResult)

	var buildPlatform builder.Platform
	var err error
	if platformFlag != "" {
		buildPlatform, err = builder.ParsePlatform(platformFlag)
		if err != nil {
			return "", "", nil, false, fmt.Errorf("build: %w", err)
		}
	}

	for i, stage := range cfg.Stages {
		fmt.Fprintf(infoW, "[stage %d/%d] Building %q (%s)...\n", i+1, len(cfg.Stages), stage.Name, stage.Lang)

		stageLang, err := builder.ParseLang(stage.Lang)
		if err != nil {
			return "", "", nil, false, fmt.Errorf("build stage %q: %w", stage.Name, err)
		}

		detected, err := builder.DetectLanguage(srcPath, stageLang)
		if err != nil {
			return "", "", nil, false, fmt.Errorf("build stage %q: %w", stage.Name, err)
		}
		driver, err := builder.GetDriver(detected)
		if err != nil {
			return "", "", nil, false, fmt.Errorf("build stage %q: %w", stage.Name, err)
		}

		var stagePkgs []pkg.File
		stagePkgs = append(stagePkgs, pkgFiles...)

		for _, cf := range stage.CopyFrom {
			prev, ok := stageOutputs[cf.Stage]
			if !ok {
				return "", "", nil, false, fmt.Errorf("build stage %q: copy_from references unknown stage %q", stage.Name, cf.Stage)
			}
			if prev.binaryPath == "" {
				return "", "", nil, false, fmt.Errorf("build stage %q: copy_from stage %q has no binary output", stage.Name, cf.Stage)
			}
			var reference *pkg.Reference
			for _, f := range prev.pkgFiles {
				if f.HostPath == prev.binaryPath {
					reference = f.Reference
					break
				}
			}
			stagePkgs = append(stagePkgs, pkg.File{
				HostPath:  prev.binaryPath,
				Reference: reference,
				GuestPath: copyFromGuestPath(cf, prev.binaryPath),
			})
		}

		var driverPkgPaths []string
		for _, pf := range stagePkgs {
			driverPkgPaths = append(driverPkgPaths, pf.HostPath)
		}

		result, err := driver.Build(cmd.Context(), srcPath, builder.Options{
			Entrypoint:     stage.Entrypoint,
			BuildArgs:      stage.Args,
			PkgFiles:       driverPkgPaths,
			Platform:       buildPlatform,
			Output:         subW,
			InstallScripts: cfg.Build.InstallScripts,
			Sandbox:        sandbox,
		})
		if err != nil {
			return "", "", nil, false, fmt.Errorf("build stage %q (%s): %w", stage.Name, stage.Lang, err)
		}

		switch {
		case result.BinaryPath != "":
			stageOutputs[stage.Name] = &stageResult{
				binaryPath: result.BinaryPath,
				pkgFiles:   stagePkgs,
			}
		case result.SourceDir != "":
			// As in a single-language build, a runtime the user named with
			// --pkg (e.g. nanovms/node:20) replaces the automatic one.
			resolvedPkgs, err := resolveAutoPackages(cmd.Context(), filterCoveredAutoPkgs(result.Packages, userPkgs), pkgSource)
			if err != nil {
				return "", "", nil, false, fmt.Errorf("build stage %q: resolve packages: %w", stage.Name, err)
			}
			stagePkgs = append(stagePkgs, resolvedPkgs...)

			runtimeBinary, runtimeGuest, err := findRuntimeBinary(append(append([]pkg.File{}, resolvedPkgs...), pkgFiles...), detected)
			if err != nil {
				return "", "", nil, false, fmt.Errorf("build stage %q: %w", stage.Name, err)
			}

			stageOutputs[stage.Name] = &stageResult{
				binaryPath:  runtimeBinary,
				programPath: runtimeGuest,
				sourceDir:   result.SourceDir,
				pkgFiles:    stagePkgs,
			}
		default:
			return "", "", nil, false, fmt.Errorf("build stage %q: driver returned empty result", stage.Name)
		}
	}

	finalStage := cfg.Stages[len(cfg.Stages)-1]
	finalResult := stageOutputs[finalStage.Name]
	if finalResult == nil {
		return "", "", nil, false, fmt.Errorf("build: final stage %q has no output", finalStage.Name)
	}

	// A stage binary is a temporary build artifact to clean up only when it came
	// from a compiled language (sourceDir empty). Interpreted final stages return
	// a package-store runtime path, which must not be deleted.
	return finalResult.binaryPath, finalResult.programPath, finalResult.pkgFiles, finalResult.sourceDir == "", nil
}

func defaultToolsPath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return filepath.Join(".jerboa", "tools")
	}
	return filepath.Join(home, ".jerboa", "tools")
}

// sourceDateEpoch returns SOURCE_DATE_EPOCH (seconds since the Unix epoch) as
// an RFC 3339 time, or "" when it is unset or invalid. Reproducible-build
// tooling sets it so the image manifest carries a fixed creation time.
func sourceDateEpoch() string {
	v := strings.TrimSpace(os.Getenv("SOURCE_DATE_EPOCH"))
	if v == "" {
		return ""
	}
	secs, err := strconv.ParseInt(v, 10, 64)
	if err != nil || secs < 0 {
		return ""
	}
	return time.Unix(secs, 0).UTC().Format(time.RFC3339)
}

// buildLayout is the layout to build an image for kernel with. An image for
// the Rust kernel has none: the kernel is loaded by the VMM and the disk is
// its root file system.
func buildLayout(kernel, layout string, layoutChosen bool, arch string) (string, error) {
	switch kernel {
	case image.KernelC:
		return image.ParseLayout(resolveLayout(layout, arch))
	case image.KernelJerboa:
		if layoutChosen && layout != "" {
			return "", fmt.Errorf("--layout does not apply to an image for the jerboa kernel")
		}
		return image.LayoutStandard, nil
	default:
		return "", fmt.Errorf("--kernel %q: want jerboa, or none for the C kernel", kernel)
	}
}

// resolveLayout returns the image layout to build when neither --layout nor
// [build] layout chose one: compact, which Firecracker, native ARM64 QEMU and
// QEMU with KVM boot by loading the kernel directly. x86 images built on macOS
// can only run under x86 emulation, which boots through the BIOS boot code of
// a standard image.
func resolveLayout(layout, arch string) string {
	if layout != "" {
		return layout
	}
	if runtime.GOOS == "darwin" && arch == "amd64" {
		return "standard"
	}
	return image.LayoutCompact
}
