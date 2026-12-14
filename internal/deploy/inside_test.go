package deploy

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/getgroupmy/get.host/internal/executor"
)

// TestWhereIs runs the real shell function against a checkout full of links.
func TestWhereIs(t *testing.T) { checkWhereIs(t) }

// TestWhereIsWithTheReadlinkOfAMac runs the same checks with a readlink that prints what the one of
// macOS prints: no newline of its own after a target that ends in one, so that "real" and "real\n"
// look the same unless it is asked for the target alone. A Linux machine would not show the difference.
func TestWhereIsWithTheReadlinkOfAMac(t *testing.T) {
	const system = "/usr/bin/readlink"
	if _, err := os.Stat(system); err != nil {
		t.Skip("no " + system + " to stand in for")
	}
	bin := t.TempDir()
	used := filepath.Join(bin, "used")
	script := "#!/bin/bash\n" +
		": >> '" + used + "'\n" +
		"nonl=0\n" +
		"if [ \"$1\" = \"-n\" ]; then nonl=1; shift; fi\n" +
		"t=$(" + system + " -n \"$1\" && printf x) || exit 1\n" +
		"t=${t%x}\n" +
		"printf '%s' \"$t\"\n" +
		"if [ \"$nonl\" = 0 ]; then case \"$t\" in *$'\\n') ;; *) printf '\\n' ;; esac; fi\n"
	if err := os.WriteFile(filepath.Join(bin, "readlink"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	checkWhereIs(t)
	if _, err := os.Stat(used); err != nil {
		t.Error("the stand-in was not what answered: this test checked the system's readlink instead")
	}
}

func checkWhereIs(t *testing.T) {
	base := t.TempDir()
	root := filepath.Join(base, "src")
	outside := filepath.Join(base, "outside")
	for _, d := range []string{"app", "docker", "d"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.MkdirAll(filepath.Join(outside, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{
		filepath.Join(root, "Dockerfile"), filepath.Join(root, "real"), filepath.Join(root, "docker", "Dockerfile.prod"),
		filepath.Join(root, "d", "Dockerfile"), filepath.Join(outside, "secret"), filepath.Join(outside, "dir", "Dockerfile"),
	} {
		if err := os.WriteFile(f, []byte("x\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	links := map[string]string{
		"link-in":       "docker/Dockerfile.prod",
		"abs-in":        filepath.Join(root, "Dockerfile"),
		"link-out":      "../outside/secret",
		"abs-out":       filepath.Join(outside, "secret"),
		"dir-in":        "docker",
		"dir-in-slash":  "docker/",
		"dir-out":       "../outside/dir",
		"chain":         "link-in",
		"chain-out":     "link-out",
		"loop":          "loop",
		"dangling":      "nowhere",
		"app/up":        "../docker",
		"app/far-up":    "../../outside/secret",
		"to-root":       ".",
		"to-base":       "..",
		"to-slash":      "/",
		"real\n":        filepath.Join(outside, "secret"), // a name one newline away from an honest file
		"newline-file":  "real\n",
		"d\n":           "../outside/dir", // … and from an honest directory
		"newline-dir":   "d\n/Dockerfile",
		"-dash":         "Dockerfile",
		"spaced name":   "docker/Dockerfile.prod",
		"docker/up-out": "../../outside/dir/Dockerfile",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	r := &run{ex: &executor.Local{Base: base}}
	cases := map[string]string{
		"":                         pathInside, // the checkout itself
		"app":                      pathInside,
		"Dockerfile":               pathInside,
		"docker/Dockerfile.prod":   pathInside,
		"link-in":                  pathInside,
		"abs-in":                   pathInside,
		"dir-in":                   pathInside,
		"dir-in/Dockerfile.prod":   pathInside,
		"dir-in-slash":             pathInside,
		"chain":                    pathInside,
		"app/up":                   pathInside,
		"app/up/Dockerfile.prod":   pathInside,
		"to-root":                  pathInside,
		"to-root/Dockerfile":       pathInside,
		"-dash":                    pathInside,
		"spaced name":              pathInside,
		"link-out":                 pathOutside,
		"abs-out":                  pathOutside,
		"dir-out":                  pathOutside,
		"dir-out/Dockerfile":       pathOutside,
		"chain-out":                pathOutside,
		"loop":                     pathOutside,
		"dangling":                 pathMissing,
		"app/far-up":               pathOutside,
		"to-base":                  pathOutside,
		"to-base/outside/secret":   pathOutside,
		"to-slash":                 pathOutside,
		"to-slash/etc":             pathOutside,
		"newline-file":             pathOutside,
		"newline-dir":              pathOutside,
		"docker/up-out":            pathOutside,
		"nothing-here":             pathMissing,
		"app/nothing-here":         pathMissing,
		"nothing-here/Dockerfile":  pathMissing,
		"Dockerfile/not-a-dir":     pathMissing,
		"dir-out/nothing-here":     pathMissing,
		"real":                     pathInside,
		"d/Dockerfile":             pathInside,
		"app/../docker":            pathInside,
		"app/up/../Dockerfile":     pathInside, // physically docker/.. = the checkout
		"dir-out/../secret":        pathOutside,
		"dir-out/../../src/real":   pathInside, // leaves and comes back: where it ends is what counts
		"app/up/../../outside/dir": pathOutside,
	}
	for rel, want := range cases {
		// as written: filepath.Join would tidy the dots away
		got, err := r.whereIs(context.Background(), root, root+"/"+rel)
		if err != nil {
			t.Errorf("%q: %v", rel, err)
			continue
		}
		if got != want {
			t.Errorf("%q leads %s, want %s", rel, got, want)
		}
	}

	// a checkout that is itself reached through a link is still one checkout
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(root, alias); err != nil {
		t.Fatal(err)
	}
	for rel, want := range map[string]string{"Dockerfile": pathInside, "link-out": pathOutside, "dir-in": pathInside} {
		if got, err := r.whereIs(context.Background(), alias, filepath.Join(alias, rel)); err != nil || got != want {
			t.Errorf("through a linked checkout, %q leads %s (%v), want %s", rel, got, err, want)
		}
	}
	// a directory next to the checkout whose name starts with the checkout's is not inside it
	sibling := root + "-other"
	if err := os.MkdirAll(sibling, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(sibling, filepath.Join(root, "sibling")); err != nil {
		t.Fatal(err)
	}
	if got, err := r.whereIs(context.Background(), root, filepath.Join(root, "sibling")); err != nil || got != pathOutside {
		t.Errorf("a sibling directory leads %s (%v), want %s", got, err, pathOutside)
	}
	// without a checkout there is nothing to be inside of
	if _, err := r.whereIs(context.Background(), filepath.Join(base, "no-checkout"), filepath.Join(base, "no-checkout", "x")); err == nil {
		t.Error("a missing checkout was accepted")
	}
}
