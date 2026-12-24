package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// releaseTag is the tag of this repository's GitHub release the libraries
// and iOS frameworks are published under, which nsgo-natives.yaml downloads
// them from. Its assets never change: libraries built again, or published
// for another target, go out under a new tag.
const releaseTag = "ffmpeg-" + FFmpegVersion + "-2"

// releaseRepo is the repository releaseTag is a release of.
const releaseRepo = "nsgo-dev/nsgo-media"

const releaseURL = "https://github.com/" + releaseRepo + "/releases/download/" + releaseTag + "/"

// nativeTargets are the targets of NSGo's native-library manifest, version
// 2, in its order, and whether tools/ffmpeg builds libraries for them; NSGo
// packages none for the others.
var nativeTargets = []struct {
	name  string
	built bool
}{
	{"macos_arm64", true}, {"macos_x64", true},
	{"windows_arm64", true}, {"windows_x64", true},
	{"linux_arm64", true}, {"linux_x64", true},
	{"ios", true}, {"ios_simulator", true},
	{"tvos", false}, {"tvos_simulator", false},
}

// linuxPackages are the manifest's linux entries: the Debian and Arch
// packages an app's Linux packages depend on: the libraries load libva
// for VAAPI.
const linuxPackages = `linux:
  linux_arm64:
    depends:
      deb: [libva2, libva-drm2]
      arch: [libva]
  linux_x64:
    depends:
      deb: [libva2, libva-drm2]
      arch: [libva]
`

// Notices the manifest lists, as package-relative paths. NSGo reads a
// file named COPYING as a license, which must be one it recognizes, and
// one named NOTICE or PATENTS as a notice going with it.
const (
	noticesDir    = "notices"
	lgplNotice    = noticesDir + "/COPYING.LGPLv2.1"
	libxml2Notice = noticesDir + "/COPYING.libxml2"
	patchNotice   = noticesDir + "/NOTICE-" + patchName
)

func buildNotice(target string) string { return noticesDir + "/" + target + "/NOTICE-BUILD.txt" }

// archiveNotices maps the notices of an archive to the manifest's paths;
// BUILD.txt differs by target.
func archiveNotices(target string) map[string]string {
	m := map[string]string{
		"COPYING.LGPLv2.1": lgplNotice,
		"COPYING.libxml2":  libxml2Notice,
		patchName:          patchNotice,
		"BUILD.txt":        buildNotice(target),
	}
	t, _ := targetByName(target)
	for _, name := range codecNotices(t) {
		m[name] = noticesDir + "/" + name
	}
	return m
}

// nvidiaNotice is the license of nv-codec-headers, whose loader of NVIDIA's
// driver is compiled into libavutil and libavcodec.
const nvidiaNotice = "COPYING.nv-codec-headers"

// codecNotices are the licenses, and the patent licenses that must go with
// them, of what t's libavcodec links statically, by their names in the
// archive.
func codecNotices(t target) []string {
	names := []string{"COPYING.libvpx", "COPYING.opus", "COPYING.lame", "COPYING.dav1d", "PATENTS.dav1d"}
	if t.aom() {
		names = append(names, "COPYING.libaom", "COPYING.libaom-fastfeat", "COPYING.libaom-vector", "PATENTS.libaom")
	}
	switch {
	case t.os == "windows" && t.arch == "x86_64":
		names = append(names, "COPYING.libvpl")
	case t.os == "linux":
		names = append(names, "COPYING.openh264")
	}
	if t.nvidia() {
		names = append(names, nvidiaNotice)
	}
	return names
}

// writeNatives takes the archives and source in out, which a build wrote,
// and writes:
//
//   - out/release: the files to publish under releaseTag, each desktop
//     target's libraries as <target>-<file>, each iOS target's framework
//     binaries as <target>-<name>, every archive, and FFmpeg's source with
//     its diff;
//   - pkg/nsgo-natives.yaml, declaring those libraries and frameworks by
//     their URLs and SHA-256, and the Linux packages they need, with their
//     notices under pkg/notices.
func writeNatives(out, pkg string) error {
	release := filepath.Join(out, "release")
	if err := os.RemoveAll(release); err != nil {
		return err
	}
	if err := os.MkdirAll(release, 0o755); err != nil {
		return err
	}
	if err := os.RemoveAll(filepath.Join(pkg, noticesDir)); err != nil {
		return err
	}
	notices := map[string][]byte{}
	var yaml strings.Builder
	yaml.WriteString("# Written by go run ./tools/ffmpeg -natives: the FFmpeg libraries and\n# frameworks NSGo's tool puts into an app, published as release " + releaseTag + ",\n# and the Linux packages they need.\nversion: 2\nlibraries:\n")
	for _, nt := range nativeTargets {
		if !nt.built {
			fmt.Fprintf(&yaml, "  %s: []\n", nt.name)
			continue
		}
		fmt.Fprintf(&yaml, "  %s:\n", nt.name)
		files, err := readArchive(filepath.Join(out, archiveFile(nt.name)))
		if err != nil {
			return fmt.Errorf("%s: %w", nt.name, err)
		}
		for from, to := range archiveNotices(nt.name) {
			data, ok := files[from]
			if !ok {
				return fmt.Errorf("%s has no %s", archiveFile(nt.name), from)
			}
			if prev, ok := notices[to]; ok && !bytes.Equal(prev, data) {
				return fmt.Errorf("%s differs between the archives", from)
			}
			notices[to] = data
		}
		t, _ := targetByName(nt.name)
		for _, lib := range libraries {
			if t.ios() {
				// A framework is published as its binary alone; NSGo writes
				// its Info.plist.
				name := "lib" + lib
				data, ok := files[name+".framework/"+name]
				if !ok {
					return fmt.Errorf("%s holds no %s.framework", archiveFile(nt.name), name)
				}
				asset := nt.name + "-" + name
				if err := os.WriteFile(filepath.Join(release, asset), data, 0o644); err != nil {
					return err
				}
				writeLibrary(&yaml, name+".framework", asset, data, libraryNotices(nt.name, lib))
				continue
			}
			re := libraryFile(t, lib)
			names := slices.Sorted(func(yield func(string) bool) {
				for name := range files {
					if re.MatchString(name) && !yield(name) {
						return
					}
				}
			})
			if len(names) != 1 {
				return fmt.Errorf("%s holds %d libraries for %s", archiveFile(nt.name), len(names), lib)
			}
			name, data := names[0], files[names[0]]
			asset := nt.name + "-" + name
			if err := os.WriteFile(filepath.Join(release, asset), data, 0o644); err != nil {
				return err
			}
			writeLibrary(&yaml, name, asset, data, libraryNotices(nt.name, lib))
		}
	}
	yaml.WriteString(linuxPackages)
	for _, t := range targets {
		if err := copyFile(filepath.Join(out, archiveFile(t.name)), filepath.Join(release, archiveFile(t.name))); err != nil {
			return err
		}
	}
	for _, name := range []string{ffmpegSource.name, lameSource.name, patchName} {
		if err := copyFile(filepath.Join(out, "source", name), filepath.Join(release, name)); err != nil {
			return err
		}
	}
	for rel, data := range notices {
		p := filepath.Join(pkg, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(p, data, 0o644); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(pkg, "nsgo-natives.yaml"), []byte(yaml.String()), 0o644); err != nil {
		return err
	}
	fmt.Printf("== publish %s as release %s, then commit %s\n", release, releaseTag, pkg)
	return nil
}

// libraryNotices are the notices of one of target's libraries.
func libraryNotices(target, lib string) []string {
	licenses := []string{lgplNotice, buildNotice(target)}
	t, _ := targetByName(target)
	switch lib {
	case "avutil":
		if t.nvidia() {
			licenses = append(licenses, noticesDir+"/"+nvidiaNotice)
		}
	case "avformat":
		// Only libavformat links libxml2 and holds the change.
		licenses = append(licenses, libxml2Notice, patchNotice)
	case "avcodec":
		for _, name := range codecNotices(t) {
			licenses = append(licenses, noticesDir+"/"+name)
		}
	}
	return licenses
}

func writeLibrary(yaml *strings.Builder, name, asset string, data []byte, licenses []string) {
	sum := sha256.Sum256(data)
	fmt.Fprintf(yaml, "    - name: %s\n      url: %s\n      sha256: %q\n      licenses: [%s]\n",
		name, releaseURL+asset, hex.EncodeToString(sum[:]), strings.Join(licenses, ", "))
}

func archiveFile(target string) string { return "ffmpeg-" + FFmpegVersion + "-" + target + ".zip" }

// readArchive reads the files of a zip archive by their paths in it.
func readArchive(name string) (map[string][]byte, error) {
	zr, err := zip.OpenReader(name)
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	files := map[string][]byte{}
	for _, f := range zr.File {
		if f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		data, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		files[f.Name] = data
	}
	return files, nil
}

func copyFile(from, to string) error {
	data, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	return os.WriteFile(to, data, 0o644)
}
