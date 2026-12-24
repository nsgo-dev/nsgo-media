package main

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
)

// buildDav1d compiles the dav1d AV1 decoder into a static library for t
// with cc, avoiding Meson: its sources, the ones that differ by bit depth
// once for 8 and once for 16, and its assembly, by nasm on x86, under the
// config.h dav1dConfig writes in place of Meson's.
func (b *builder) buildDav1d(t target, cc string, env []string) (string, error) {
	src, err := b.unpack(dav1dSource, strings.TrimSuffix(dav1dSource.name, ".tar.xz"))
	if err != nil {
		return "", err
	}
	dest := filepath.Join(b.work, "deps", t.name, "dav1d")
	lib := filepath.Join(dest, "lib", "libdav1d.a")
	if _, err := os.Stat(lib); err == nil {
		return dest, nil
	}
	dir := filepath.Join(b.work, "build", t.name+"-dav1d")
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	for _, d := range []string{dir, filepath.Join(dest, "lib")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return "", err
		}
	}
	header, asm := dav1dConfig(t)
	for name, text := range map[string]string{
		"config.h":      header,
		"config.asm":    asm,
		"vcs_version.h": fmt.Sprintf("#define DAV1D_VERSION %q\n", strings.TrimSuffix(strings.TrimPrefix(dav1dSource.name, "dav1d-"), ".tar.xz")),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			return "", err
		}
	}

	compile := append(strings.Fields(cc), "-O3", "-std=c99", "-DNDEBUG", "-fPIC", "-fvisibility=hidden", "-fomit-frame-pointer", "-ffast-math",
		"-I"+dir, "-I"+src, "-I"+filepath.Join(src, "include"), "-I"+filepath.Join(src, "include", "dav1d"))
	if t.os == "linux" {
		compile = append(compile, "-D_GNU_SOURCE")
	}
	if t.arch == "arm64" {
		compile = append(compile, "-fno-align-functions")
	}
	patterns := []string{"src/*.c"}
	if t.os == "windows" {
		patterns = append(patterns, "src/win32/thread.c")
	}
	if t.arch == "x86_64" {
		patterns = append(patterns, "src/x86/cpu.c", "src/x86/*.asm")
	} else {
		patterns = append(patterns, "src/arm/cpu.c", "src/arm/64/*.S")
	}
	var commands [][]string
	var objs []string
	add := func(file, suffix string, command ...string) {
		obj := filepath.Join(dir, strings.TrimSuffix(filepath.Base(file), filepath.Ext(file))+suffix+".o")
		commands = append(commands, append(command, file, "-o", obj))
		objs = append(objs, obj)
	}
	for _, pattern := range patterns {
		files, err := filepath.Glob(filepath.Join(src, filepath.FromSlash(pattern)))
		if err != nil {
			return "", err
		}
		if len(files) == 0 {
			return "", fmt.Errorf("dav1d has no %s", pattern)
		}
		for _, f := range files {
			switch name := filepath.Base(f); {
			case strings.HasSuffix(name, ".asm"):
				if name != "filmgrain_common.asm" { // included by others
					add(f, "_asm", b.nasm, "-f", nasmFormat(t), "-I", src+"/src/", "-I", dir+"/")
				}
			case strings.HasSuffix(name, ".S"):
				if name != "util.S" && !strings.HasSuffix(name, "_tmpl.S") { // included by others
					add(f, "_asm", append(slices.Clone(compile), "-c")...)
				}
			case strings.HasSuffix(name, "_tmpl.c"):
				for _, depth := range []string{"8", "16"} {
					add(f, "_"+depth, append(slices.Clone(compile), "-DBITDEPTH="+depth, "-c")...)
				}
			default:
				// The CPU detection of src/ and that of the architecture are both cpu.c.
				add(f, "_"+filepath.Base(filepath.Dir(f)), append(slices.Clone(compile), "-c")...)
			}
		}
	}
	if err := b.runAll(src, env, commands); err != nil {
		return "", fmt.Errorf("dav1d: %w", err)
	}
	ar := []string{"ar"}
	if t.zig != "" {
		ar = []string{b.zig, "ar"}
	}
	if err := run(dir, env, ar[0], slices.Concat(ar[1:], []string{"rcs", lib}, objs)...); err != nil {
		return "", fmt.Errorf("dav1d ar: %w", err)
	}
	return dest, os.CopyFS(filepath.Join(dest, "include"), os.DirFS(filepath.Join(src, "include")))
}

// dav1dConfig is the config.h and config.asm dav1d's Meson build would write
// for t.
func dav1dConfig(t target) (header, asm string) {
	is := func(v bool) int {
		if v {
			return 1
		}
		return 0
	}
	x86, linux, windows := t.arch == "x86_64", t.os == "linux", t.os == "windows"
	// Apple's CPUs have no SVE outside its streaming mode.
	sve := !x86 && t.os != "darwin"
	var h, a strings.Builder
	for _, d := range []struct {
		name  string
		value any
	}{
		{"ARCH_X86", is(x86)}, {"ARCH_X86_32", 0}, {"ARCH_X86_64", is(x86)},
		{"ARCH_AARCH64", is(!x86)}, {"ARCH_ARM", 0},
		{"ARCH_LOONGARCH", 0}, {"ARCH_LOONGARCH32", 0}, {"ARCH_LOONGARCH64", 0},
		{"ARCH_PPC64LE", 0}, {"ARCH_RISCV", 0}, {"ARCH_RV32", 0}, {"ARCH_RV64", 0},
		{"ENDIANNESS_BIG", 0},
		{"CONFIG_8BPC", 1}, {"CONFIG_16BPC", 1}, {"CONFIG_LOG", 1}, {"CONFIG_ASM_DEBUG", 0},
		{"HAVE_ASM", 1}, {"TRIM_DSP_FUNCTIONS", 1}, {"HAVE_C11_GENERIC", 1},
		{"HAVE_AS_FUNC", 0}, {"HAVE_AS_ARCH_DIRECTIVE", is(!x86)},
		{"HAVE_AS_ARCHEXT_DOTPROD_DIRECTIVE", is(!x86)}, {"HAVE_DOTPROD", is(!x86)},
		{"HAVE_AS_ARCHEXT_I8MM_DIRECTIVE", is(!x86)}, {"HAVE_I8MM", is(!x86)},
		{"HAVE_AS_ARCHEXT_SVE_DIRECTIVE", is(sve)}, {"HAVE_SVE", is(sve)},
		{"HAVE_AS_ARCHEXT_SVE2_DIRECTIVE", is(sve)}, {"HAVE_SVE2", is(sve)},
		{"HAVE_CLOCK_GETTIME", is(!windows)}, {"HAVE_SIGACTION", is(!windows)},
		{"HAVE_POSIX_MEMALIGN", is(!windows)}, {"HAVE_MEMALIGN", 0}, {"HAVE_ALIGNED_ALLOC", 0},
		{"HAVE_SYS_TYPES_H", 1}, {"HAVE_UNISTD_H", 1}, {"HAVE_IO_H", is(windows)},
		{"HAVE_DLSYM", is(linux)}, {"HAVE_GETAUXVAL", is(linux && !x86)}, {"HAVE_ELF_AUX_INFO", 0},
		{"HAVE_PTHREAD_NP_H", 0}, {"HAVE_PTHREAD_SET_NAME_NP", 0}, {"HAVE_PTHREAD_SETNAME_NP", is(!windows)},
		{"HAVE_PTHREAD_GETAFFINITY_NP", is(linux)}, {"HAVE_PTHREAD_SETAFFINITY_NP", is(linux)},
	} {
		fmt.Fprintf(&h, "#define %s %v\n", d.name, d.value)
	}
	if !x86 {
		h.WriteString("#define AS_ARCH_LEVEL armv8.6-a+crc\n")
	}
	if windows {
		h.WriteString("#define _WIN32_WINNT 0x0601\n#define UNICODE 1\n#define _UNICODE 1\n#define __USE_MINGW_ANSI_STDIO 1\n#define _FILE_OFFSET_BITS 64\n")
	}
	a.WriteString("%define private_prefix dav1d\n%define ARCH_X86_32 0\n%define ARCH_X86_64 1\n%define PIC 1\n%define STACK_ALIGNMENT 16\n%define FORCE_VEX_ENCODING 0\n")
	if t.os == "darwin" {
		h.WriteString("#define PREFIX 1\n")
		a.WriteString("%define PREFIX 1\n")
	}
	return h.String(), a.String()
}

// nasmFormat is the object format nasm writes for t.
func nasmFormat(t target) string {
	return map[string]string{"darwin": "macho64", "windows": "win64", "linux": "elf64"}[t.os]
}

func dav1dEnv(dir string) []string {
	return []string{"NSGO_MEDIA_DAV1D_CFLAGS=-I" + filepath.Join(dir, "include"), "NSGO_MEDIA_DAV1D_LIBS=-L" + filepath.Join(dir, "lib") + " -ldav1d"}
}

// buildLibaom compiles libaom's AV1 encoder into a static library for t with
// cc and cxx: its real-time mode for 8-bit pictures alone, which codec's
// low-latency streams use and which is half the size of the whole encoder.
// FFmpeg decodes AV1 with dav1d.
func (b *builder) buildLibaom(t target, cc, cxx string, env []string) (string, error) {
	src, err := b.unpack(libaomSource, strings.TrimSuffix(libaomSource.name, ".tar.gz"))
	if err != nil {
		return "", err
	}
	dest := filepath.Join(b.work, "deps", t.name, "libaom")
	if _, err := os.Stat(filepath.Join(dest, "lib", "libaom.a")); err == nil {
		return dest, nil
	}
	cmake, err := b.ensureCMake()
	if err != nil {
		return "", err
	}
	dir := filepath.Join(b.work, "build", t.name+"-libaom")
	if err := os.RemoveAll(dir); err != nil {
		return "", err
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	args := []string{
		"-G", "Unix Makefiles", "-S", src, "-B", dir,
		"-DCMAKE_BUILD_TYPE=Release", "-DCMAKE_INSTALL_PREFIX=" + dest, "-DCMAKE_INSTALL_LIBDIR=lib",
		"-DCMAKE_SYSTEM_NAME=" + map[string]string{"darwin": "Darwin", "windows": "Windows", "linux": "Linux"}[t.os],
		"-DCMAKE_SYSTEM_PROCESSOR=" + t.gnuArch(), "-DAOM_TARGET_CPU=" + t.arch,
		"-DBUILD_SHARED_LIBS=0", "-DCONFIG_PIC=1",
		"-DCONFIG_AV1_DECODER=0", "-DCONFIG_REALTIME_ONLY=1", "-DCONFIG_AV1_HIGHBITDEPTH=0", "-DCONFIG_LIBYUV=0", "-DCONFIG_WEBM_IO=0",
		"-DENABLE_APPS=0", "-DENABLE_DOCS=0", "-DENABLE_EXAMPLES=0", "-DENABLE_TESTS=0", "-DENABLE_TOOLS=0",
	}
	if t.arch == "x86_64" {
		args = append(args, "-DENABLE_NASM=1")
	}
	if t.zig != "" {
		// The tool stands in for the compilers, as Zig takes no -march, which
		// libaom gives its AArch64 variants.
		cc, cxx = b.tool+" -as cc", b.tool+" -as c++"
	}
	programs := map[string]string{"C_COMPILER": cc, "CXX_COMPILER": cxx}
	if t.zig != "" {
		programs["AR"], programs["RANLIB"] = b.zig+" ar", b.zig+" ranlib"
	}
	// CMake takes a program's path without arguments, so each is a script.
	for _, name := range slices.Sorted(maps.Keys(programs)) {
		script := filepath.Join(dir, strings.ToLower(name))
		if err := os.WriteFile(script, []byte("#!/bin/sh\nexec "+programs[name]+" \"$@\"\n"), 0o755); err != nil {
			return "", err
		}
		args = append(args, "-DCMAKE_"+name+"="+script)
	}
	// libaom looks for nasm in NASM_PATH.
	env = append(slices.Clone(env), "NASM_PATH="+filepath.Join(b.work, "host", "bin"), "ZIG_GLOBAL_CACHE_DIR="+filepath.Join(b.work, "zig-cache"))
	if err := run(dir, env, cmake, args...); err != nil {
		return "", fmt.Errorf("libaom configure: %w", err)
	}
	if err := run(dir, env, "make", fmt.Sprintf("-j%d", b.jobs)); err != nil {
		return "", fmt.Errorf("libaom make: %w", err)
	}
	if err := run(dir, env, "make", "install"); err != nil {
		return "", fmt.Errorf("libaom install: %w", err)
	}
	return dest, nil
}

func libaomEnv(t target, dir string) []string {
	libs := "-L" + filepath.Join(dir, "lib") + " -laom"
	if t.os == "linux" {
		libs += " -lm -lpthread"
	}
	return []string{"NSGO_MEDIA_AOM_CFLAGS=-I" + filepath.Join(dir, "include"), "NSGO_MEDIA_AOM_LIBS=" + libs}
}

// ensureCMake unpacks the pinned CMake and returns its program.
func (b *builder) ensureCMake() (string, error) {
	d := cmakeToolchain()
	dir, err := b.unpack(d, strings.TrimSuffix(d.name, ".tar.gz"))
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		dir = filepath.Join(dir, "CMake.app", "Contents")
	}
	return filepath.Join(dir, "bin", "cmake"), nil
}

// runAll runs commands in dir, as many at once as the builder's jobs, and
// returns their failures with what they printed.
func (b *builder) runAll(dir string, env []string, commands [][]string) error {
	errs := make([]error, len(commands))
	slots := make(chan struct{}, max(1, b.jobs))
	var wg sync.WaitGroup
	for i, c := range commands {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			cmd := exec.Command(c[0], c[1:]...)
			cmd.Dir, cmd.Env = dir, env
			if out, err := cmd.CombinedOutput(); err != nil {
				errs[i] = fmt.Errorf("%s: %w\n%s", strings.Join(c, " "), err, out)
			}
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// headerLicense is the text of the comment a C header starts with.
func headerLicense(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	comment, _, ok := strings.Cut(strings.TrimPrefix(string(data), "/*\n"), " */")
	if !ok || !strings.HasPrefix(string(data), "/*\n") {
		return "", fmt.Errorf("%s does not start with a comment", path)
	}
	var out strings.Builder
	for line := range strings.Lines(comment) {
		out.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, " *"), " "))
	}
	return out.String(), nil
}
