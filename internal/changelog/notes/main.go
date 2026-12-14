// Command notes prints what the release workflow needs from CHANGELOG.md: the newest released version
// (-version) or what changed in it (-notes). It reads the changelog the way GET.host itself does.
package main

import (
	"flag"
	"fmt"
	"os"

	gethost "github.com/getgroupmy/get.host"
	"github.com/getgroupmy/get.host/internal/changelog"
)

func main() {
	version := flag.Bool("version", false, "print the newest released version (X.Y.Z)")
	notes := flag.Bool("notes", false, "print the notes of the newest released version")
	flag.Parse()
	entries, err := changelog.Parse(gethost.Changelog)
	if err != nil {
		fail(err)
	}
	released := changelog.Released(entries)
	if len(released) == 0 {
		fail(fmt.Errorf("CHANGELOG.md has no released version yet"))
	}
	switch {
	case *version:
		fmt.Println(released[0].Version)
	case *notes:
		fmt.Println(released[0].Notes)
	default:
		fail(fmt.Errorf("say -version or -notes"))
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "CHANGELOG.md:", err)
	os.Exit(1)
}
