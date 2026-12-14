package deploy

import (
	"context"
	"fmt"
	"strings"
)

// A repository can hold symbolic links to anywhere on the server. Docker does not follow them while
// it packs a build context, but what GET.host itself opens in a checkout — the base directory, the
// Dockerfile, the ignore file — would be read from wherever a link points. insideFn defines a shell
// function that tells where a path really leads:
//
//	gh_inside ROOT PATH
//
// succeeds if PATH exists and, with every link on the way followed, lies inside ROOT. It exits with
// 4 if PATH does not exist and with 3 if it leads elsewhere (or nowhere, or in circles).
//
// Nothing here passes a path through $(…), which would drop a trailing newline: a name that ends in
// one is unusual, and exactly what somebody would use to make this look at a different file.
// readlink is asked for the target alone (-n): the newline it adds otherwise is not there on a Mac
// when the target ends in one itself, so with it the two targets "real" and "real\n" look the same.
const insideFn = `gh_inside() (
	cd -P -- "$1" || exit 2
	root=$PWD
	p=$2
	n=0
	while :; do
		while [ "$p" != / ] && [ "${p%/}" != "$p" ]; do p=${p%/}; done
		[ -L "$p" ] || break
		n=$((n+1))
		[ "$n" -le 20 ] || exit 3
		t=$(readlink -n "$p" && printf x) || exit 3
		t=${t%x}
		case "$t" in
			'') exit 3 ;;
			/*) p=$t ;;
			*) p=${p%/*}/$t ;;
		esac
	done
	[ -e "$p" ] || exit 4
	if [ -d "$p" ]; then d=$p; else d=${p%/*}; fi
	cd -P -- "${d:-/}" || exit 3
	case "$PWD/" in "$root"/*) exit 0 ;; esac
	exit 3
)`

// Where a path of a checkout leads.
const (
	pathInside  = "inside"
	pathOutside = "outside"
	pathMissing = "missing"
)

// whereIs tells where target — an absolute path in the checkout at root — really leads.
func (r *run) whereIs(ctx context.Context, root, target string) (string, error) {
	out, err := r.ex.Output(ctx, insideFn+"\ngh_inside "+q(root)+" "+q(target)+"; echo \"where=$?\"")
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fmt.Errorf("could not look at %s: %s", target, firstLine(out, err))
	}
	switch {
	case strings.HasSuffix(out, "where=0"):
		return pathInside, nil
	case strings.HasSuffix(out, "where=4"):
		return pathMissing, nil
	case strings.HasSuffix(out, "where=3"):
		return pathOutside, nil
	}
	return "", fmt.Errorf("could not look at %s: %s", target, firstLine(out, fmt.Errorf("unexpected answer")))
}
