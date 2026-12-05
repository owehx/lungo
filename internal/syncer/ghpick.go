package syncer

import (
	_ "embed"
	"strings"
)

// GHPicker is the gh stand-in sky puts in ~/.local/bin on a machine signed in to more than
// one GitHub account. gh and git otherwise use only the active account; this runs GitHub's
// gh (further along PATH) as the account that can reach the repo at hand. See ghpick.sh.
//
//go:embed ghpick.sh
var GHPicker string

const ghPickerMark = "sky-gh-picker"

// installGHPicker writes the stand-in on the machine if it changed. A gh of the person's
// own in ~/.local/bin is left alone.
func (x *run) installGHPicker() error {
	have := strings.Fields(x.shOK(`f=.local/bin/gh; [ -e "$f" ] || exit 0; if head -c 512 "$f" | grep -q ` + ghPickerMark + `; then ` + shaFn + `h "$f"; else echo theirs; fi`))
	if len(have) > 0 && (have[0] == "theirs" || have[0] == hash([]byte(GHPicker))) {
		return nil
	}
	x.change("gh: picks the GitHub account that can reach each repo")
	if x.opts.DryRun {
		return nil
	}
	_, err := x.shIn("mkdir -p .local/bin && cat > .local/bin/gh.sky && chmod 755 .local/bin/gh.sky && mv -f .local/bin/gh.sky .local/bin/gh", GHPicker)
	return err
}
