#!/bin/sh
# gh, run as the GitHub account that can reach the repo at hand. (sky-gh-picker)
# sky puts it on machines signed in to more than one GitHub account; rewritten on sync.
#
# gh and git otherwise use only the active account, so a repo that only another account
# can see fails ("Could not resolve to a Repository", "repository not found"). This finds
# the repo's owner (-R, a github.com URL or OWNER/REPO in the arguments, or this folder's
# git remotes) and runs GitHub's gh as the account that is that owner, belongs to that
# organization or (asked once, then remembered) can see the repo. git reaches it through
# its credential helper (!gh auth git-credential). GH_TOKEN set by hand wins, and when
# unsure gh runs exactly as asked. SKY_GH_PLAIN=1 turns it off.

me=$0
real=
_ifs=$IFS
IFS=:
for d in $PATH; do
	[ -n "$d" ] && [ -f "$d/gh" ] && [ -x "$d/gh" ] || continue
	[ "$d/gh" -ef "$me" ] && continue
	head -c 512 "$d/gh" 2>/dev/null | grep -q sky-gh-picker && continue
	real=$d/gh
	break
done
IFS=$_ifs
if [ -z "$real" ]; then
	echo "gh: GitHub's gh isn't installed here (only sky's account picker is: $me)" >&2
	exit 127
fi
if [ -n "${GH_TOKEN:-}${GITHUB_TOKEN:-}${SKY_GH_PLAIN:-}" ]; then
	exec "$real" "$@"
fi
case ${GH_HOST:-github.com} in
github.com) ;;
*) exec "$real" "$@" ;;
esac

hosts=${GH_CONFIG_DIR:-${XDG_CONFIG_HOME:-$HOME/.config}/gh}/hosts.yml
cache=${XDG_CACHE_HOME:-$HOME/.cache}/sky/gh-accounts
active=

lower() { printf '%s' "$1" | tr '[:upper:]' '[:lower:]'; }
token() { "$real" auth token -h github.com -u "$1" 2>/dev/null; }

# accounts lists github.com's accounts from gh's hosts.yml, the active one first.
accounts() {
	awk '
		/^[^ \t#]/ { host = $1; sub(/:$/, "", host); users = 0; next }
		host != "github.com" { next }
		/^    users:/ { users = 1; next }
		/^    [^ ]/ { users = 0; if ($1 == "user:") active = $2; next }
		users && /^        [^ ]/ { u = $1; sub(/:.*/, "", u); list[++n] = u }
		END {
			if (active != "") print active
			for (i = 1; i <= n; i++) if (list[i] != active) print list[i]
		}' "$hosts" 2>/dev/null
}

# build writes the cache: the account each owner goes with (an account's own login, or an
# organization it belongs to), the active account's first so a shared organization stays
# with it. An account whose login no longer works is left out.
build() {
	mkdir -p "${cache%/*}" 2>/dev/null || return 1
	tmp=$cache.$$
	first=1
	for a in $(accounts); do
		if [ -n "$first" ]; then
			echo "active $a"
			first=
		fi
		tok=$(token "$a") && [ -n "$tok" ] || continue
		who=$(GH_TOKEN=$tok "$real" api user --jq .login 2>/dev/null) && [ -n "$who" ] || continue
		echo "owner $(lower "$who") $a"
		GH_TOKEN=$tok "$real" api --paginate user/orgs --jq '.[].login' 2>/dev/null |
			while read -r o; do
				[ -n "$o" ] && echo "owner $(lower "$o") $a"
			done
	done >"$tmp"
	if grep -q '^owner ' "$tmp" 2>/dev/null; then
		mv -f "$tmp" "$cache"
	else
		rm -f "$tmp"
		return 1
	fi
}

# ready makes sure there is a cache (rebuilt in the background when the accounts changed
# or it is half a day old) and reads the active account from it.
ready() {
	if [ ! -s "$cache" ]; then
		build || return 1
	elif [ "$hosts" -nt "$cache" ] || [ -n "$(find "$cache" -mmin +720 2>/dev/null)" ]; then
		touch "$cache"
		(build </dev/null >/dev/null 2>&1 &)
	fi
	active=$(awk '$1 == "active" { print $2; exit }' "$cache")
	return 0
}

owner_account() { awk -v o="$(lower "$1")" '$1 == "owner" && $2 == o { print $3; exit }' "$cache"; }

# repo_account prints the account for OWNER/REPO. With "probe", a repo whose owner isn't
# an account or one of their organizations is looked up on GitHub once per account (the
# active one first) and the answer remembered.
repo_account() {
	r=$(lower "$1")
	a=$(owner_account "${r%%/*}")
	if [ -z "$a" ] && [ "$2" = probe ]; then
		a=$(awk -v r="$r" '$1 == "repo" && $2 == r { print $3; exit }' "$cache")
		if [ -z "$a" ]; then
			a=-
			for x in $(awk '$1 == "active" || $1 == "owner" { print ($1 == "active" ? $2 : $3) }' "$cache" | awk '!seen[$0]++'); do
				tok=$(token "$x") && [ -n "$tok" ] || continue
				if GH_TOKEN=$tok "$real" api "repos/$1" --silent >/dev/null 2>&1; then
					a=$x
					break
				fi
			done
			echo "repo $r $a" >>"$cache"
		fi
		[ "$a" = - ] && a=
	fi
	printf '%s' "$a"
}

# repo_of prints OWNER/REPO from a github.com URL (https, ssh, or HOST/OWNER/REPO) or from
# OWNER/REPO itself.
repo_of() {
	printf '%s\n' "$1" | sed -n -E \
		-e 's#^([a-z+]+://)?([^@/]*@)?(www\.)?github\.com[:/]+([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+).*$#\4/\5#p' \
		-e 's#^([A-Za-z0-9_.-]+)/([A-Za-z0-9_.-]+)$#\1/\2#p' |
		head -n 1 | sed -e 's#\.git$##'
}

# folder_repo prints OWNER/REPO of this folder's GitHub remote. "gh" takes the one gh
# treats as the repo (gh-resolved, else upstream, github, origin); "git" takes origin first.
folder_repo() {
	rs=$(git remote 2>/dev/null) || return 0
	[ -n "$rs" ] || return 0
	pick=
	if [ "$1" = gh ]; then
		for r in $rs; do
			v=$(git config --get "remote.$r.gh-resolved" 2>/dev/null)
			case $v in
			"") ;;
			base)
				pick=$r
				break
				;;
			*/*)
				printf '%s' "$v"
				return 0
				;;
			esac
		done
		order="upstream github origin"
	else
		order="origin upstream github"
	fi
	if [ -z "$pick" ]; then
		for want in $order; do
			for r in $rs; do
				[ "$r" = "$want" ] && pick=$r && break
			done
			[ -n "$pick" ] && break
		done
	fi
	[ -n "$pick" ] || pick=$(printf '%s\n' $rs | head -n 1)
	repo_of "$(git remote get-url "$pick" 2>/dev/null)"
}

# git asking for a password (credential.helper = !gh auth git-credential).
if [ "${1:-}" = auth ] && [ "${2:-}" = git-credential ]; then
	input=$(cat)
	if [ "${3:-}" = get ] && ready; then
		field() { printf '%s\n' "$input" | sed -n "s/^$1=//p" | head -n 1; }
		answer() {
			tok=$(token "$1") && [ -n "$tok" ] || return 0
			printf 'protocol=https\nhost=github.com\nusername=%s\npassword=%s\n' "$1" "$tok"
			exit 0
		}
		if [ "$(field host)" = github.com ]; then
			user=$(field username)
			if [ -n "$user" ]; then
				# A remote naming its account (https://NAME@github.com/...) gets that account.
				for a in $(awk '$1 == "owner" { print $3 }' "$cache" | awk '!seen[$0]++'); do
					[ "$(lower "$a")" = "$(lower "$user")" ] && [ "$a" != "$active" ] && answer "$a"
				done
			else
				r=
				path=$(field path)
				[ -n "$path" ] && r=$(repo_of "github.com/$path")
				[ -n "$r" ] || r=$(folder_repo git)
				if [ -n "$r" ]; then
					a=$(repo_account "$r" probe)
					[ -n "$a" ] && [ "$a" != "$active" ] && answer "$a"
				fi
			fi
		fi
	fi
	printf '%s\n\n' "$input" | "$real" "$@"
	exit $?
fi

case ${1:-} in
"" | auth | config | alias | extension | ext | completion | version | help | --version | --help | -h)
	exec "$real" "$@"
	;;
esac
ready || exec "$real" "$@"

# Which repo or owner the command is about.
target= probe= org= guess= prev=
for arg in "$@"; do
	case $prev in
	-R | --repo)
		target=$arg probe=probe
		break
		;;
	--owner) [ -z "$org" ] && org=$arg ;;
	esac
	case $arg in
	--repo=*)
		target=${arg#--repo=} probe=probe
		break
		;;
	-R?*)
		target=${arg#-R} probe=probe
		break
		;;
	--owner=*) [ -z "$org" ] && org=${arg#--owner=} ;;
	*github.com[:/]*) [ -z "$target" ] && target=$arg probe=probe ;;
	/repos/*/* | repos/*/*)
		if [ -z "$target" ]; then
			target=$(printf '%s' "$arg" | sed -E 's#^/?repos/([^/?]+)/([^/?]+).*#\1/\2#')
			case $target in *"{"*) target= ;; *) probe=probe ;; esac
		fi
		;;
	/orgs/* | orgs/* | /users/* | users/*) [ -z "$org" ] && org=$(printf '%s' "$arg" | sed -E 's#^/?(orgs|users)/([^/?]+).*#\2#') ;;
	-*) ;;
	*/*) [ -z "$guess" ] && guess=$arg ;;
	esac
	prev=$arg
done
# gh repo clone|view|fork OWNER/REPO name a repo; elsewhere OWNER/REPO counts only when
# OWNER is known (it could be a file path).
[ "${1:-}" = repo ] && [ -z "$target" ] && [ -n "$guess" ] && target=$guess probe=probe

acct=
r=
[ -n "$target" ] && r=$(repo_of "$target")
if [ -n "$r" ]; then
	acct=$(repo_account "$r" "$probe")
elif [ -n "$org" ]; then
	acct=$(owner_account "$org")
elif [ -n "$guess" ] && r=$(repo_of "$guess") && [ -n "$r" ] && [ -n "$(owner_account "${r%%/*}")" ]; then
	acct=$(owner_account "${r%%/*}")
else
	# Commands about the person rather than a repo keep the active account.
	case "${1:-} ${2:-}" in
	"gist "* | "search "* | "codespace "* | "cs "* | "ssh-key "* | "gpg-key "* | "status "* | "org "* | "repo create" | "repo list") ;;
	*)
		r=$(folder_repo gh)
		[ -n "$r" ] && acct=$(repo_account "$r" probe)
		;;
	esac
fi
if [ -n "$acct" ] && [ "$acct" != "$active" ]; then
	tok=$(token "$acct")
	if [ -n "$tok" ]; then
		GH_TOKEN=$tok
		export GH_TOKEN
	fi
fi
exec "$real" "$@"
