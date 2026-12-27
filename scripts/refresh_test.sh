#!/bin/sh
# Tests refresh.sh in a sandbox that hides the real installation. Needs bwrap.
# The programs, sudo and systemctl are stand-ins.
set -eu
here=$(cd "$(dirname "$0")" && pwd)

if [ "${1:-}" != inside ]; then
	box=$(mktemp -d)
	trap 'rm -rf "$box"' EXIT
	bwrap --unshare-user --uid 0 --gid 0 --unshare-net --unshare-pid --die-with-parent \
		--ro-bind / / --dev /dev --proc /proc --tmpfs /tmp --tmpfs /opt --bind "$box" /mnt \
		--setenv HOME /mnt/home sh "$here/refresh_test.sh" inside
	exit
fi

run=/opt/apps/runtime
box=${HOME%/home}
new=$HOME/.agents/workspaces/pf003/release
export PATH="$box/bin:$PATH" LOG="$box/log" UP="$box/up"
mkdir -p "$box/bin"
cat >"$box/bin/sudo" <<'EOF'
#!/bin/sh
case "$*" in *"${FAIL:-no failure}") exit 1 ;; esac
case $1 in -v) echo sudo >>$LOG; exit ;; -n) shift ;; esac
exec "$@"
EOF
cat >"$box/bin/systemctl" <<'EOF'
#!/bin/sh
shift # --user
case $1 in
-q) [ -e "$UP/$3" ] ;;
stop) shift; for s; do echo "stop $s" >>$LOG; rm -f "$UP/$s"; done; [ -z "${LATE:-}" ] || echo late >"$HOME/.agents/agentboard/agentd.db" ;;
start) shift; for s; do [ "$s" != agentd ] || cat "$HOME/.agents/agentboard/saved-fields.json" >"$UP.saved" 2>/dev/null; echo "start $s" >>$LOG; [ "$s" = "${CRASH:-}" ] || touch "$UP/$s"; done ;;
esac
EOF
printf '#!/bin/sh\n' >"$box/bin/sleep"
chmod +x "$box"/bin/*

# reset puts the old version in place, without a versions file, and a new release.
reset() {
	rm -rf "$HOME" $run "$UP"
	mkdir -p "$HOME/.agents/agentboard" "$HOME/.agents/agentlens" $run/agentlens-web/assets "$new/web/assets" "$UP"
	touch "$UP/agentd" "$UP/agentlens" "$HOME/.agents/agentboard/agentd.db" "$HOME/.agents/agentlens/agentlens.db"
	echo "old agentd" >$run/agentd
	echo "old agentlens" >$run/agentlens
	# The new agentd is content if the database has nothing that AgentLens lacks.
	printf '#!/bin/sh\n# new\n[ "$1 $3" = "-db -check" ] && grep -q "receipt $(cat "$2")" "$4" && exit\necho "not copied" >&2; exit 1\n' >"$new/agentd"
	printf '#!/bin/sh\n# new\n[ "$1 $2" = "saved-fields -db" ] && echo "receipt $(cat "$3")"\n' >"$new/agentlens"
	chmod +x "$new/agentd" "$new/agentlens"
	for name in old new; do
		target=$run
		[ $name = old ] || target=$new
		printf '#!/bin/sh\n# %s\n[ -z "${RUNNING:-}" ] || echo %s\n' $name "'\"state\": \"AGENT_STATE_RUNNING\"'" >"$target/agentctl"
	done
	chmod +x $run/agentctl
	echo old >$run/agentlens-web/index.html
	echo old >$run/agentlens-web/assets/old.js
	echo new >"$new/web/index.html"
	cp "$here/versions" "$new/"
	: >"$LOG"
}

# fitting makes the old version one that every new part works with.
fitting() { cp "$here/versions" $run/; }

installed() {
	for name in agentd agentctl agentlens agentlens-web/index.html; do
		if grep -q new $run/$name; then printf '%s ' "${name%/*}"; fi
	done
}

failures=0
wrong() { echo "FAIL: $name: $*"; failures=$((failures + 1)); sed 's/^/    /' "$box/out"; }

# expect CODE INSTALLED LOG TEXT ARGUMENTS... runs refresh and compares.
expect() {
	code=$1 want=$2 log=$3 text=$4
	shift 4
	name="refresh $*"
	got=0
	echo "${ANSWER:-}" | sh "$here/refresh.sh" "$@" >"$box/out" 2>&1 || got=$?
	[ $got = "$code" ] || wrong "exit code $got"
	[ "$(installed)" = "$want" ] || wrong "installed $(installed)"
	[ "$(grep -v sudo "$LOG" | tr '\n' ',')" = "$log" ] || wrong "services: $(tr '\n' ',' <"$LOG")"
	grep -q -- "$text" "$box/out" || wrong "no \"$text\""
	[ -z "$(find /opt -name '*.new' -o -name '*.old')" ] || wrong "left temporary files"
	[ -z "$log" ] || [ -n "$(ls "$UP")" ] || wrong "services are down"
	: >"$LOG"
}
backed_up() { (cd "$HOME"/.agents/backups/* && find . -mindepth 2 -maxdepth 2 | sort | tr '\n' ' '); }
expect_backup() { [ "$(backed_up)" = "$1" ] || wrong "backup: $(backed_up)"; }

all="agentd agentctl agentlens agentlens-web "
both="stop agentd,stop agentlens,start agentd,start agentlens,"

# From an installation that has no versions file.
reset; expect 0 "$all" "$both" "reload the page"
expect_backup "./data/agentboard ./data/agentlens ./programs/agentctl ./programs/agentd ./programs/agentlens ./programs/web "
[ ! -e $run/agentlens-web/assets/old.js ] || wrong "old web files are left"
expect 0 "$all" "" "Nothing to do"
reset; expect 1 "" "" "this works: sh .*refresh.sh --stack backend$" --service agentd
reset; expect 1 "" "" "this works: sh .*refresh.sh --stack backend$" --service agentlens --stack backend
reset; expect 1 "" "" "this works: sh .*refresh.sh$" --service agentlens
reset; expect 1 "" "" "this works: sh .*refresh.sh$" --stack ui
[ ! -e "$HOME/.agents/backups" ] || wrong "made a backup"
reset; expect 0 "agentd agentctl agentlens " "$both" Installed --stack backend
expect 0 "$all" "" "Restarted: nothing" --stack ui

# Each choice where everything fits.
reset; fitting; expect 0 "agentd agentctl " "stop agentd,start agentd," Installed --service agentd --stack backend
reset; fitting; expect 0 "agentlens agentlens-web " "stop agentlens,start agentlens," "reload the page" --service agentlens
reset; fitting; expect 0 "agentlens " "stop agentlens,start agentlens," Installed --stack backend --service agentlens
expect_backup "./data/agentlens ./programs/agentlens ./programs/versions "
reset; fitting; expect 0 "agentd agentctl " "stop agentd,start agentd," "Installed: agentd agentctl" --service agentd
expect_backup "./data/agentboard ./programs/agentctl ./programs/agentd ./programs/versions "
expect 0 "$all" "stop agentlens,start agentlens," "Restarted: agentlens" --service agentlens
reset; fitting; expect 0 "agentlens-web " "" "reload the page" --stack ui
expect_backup "./programs/versions ./programs/web "
reset; fitting; expect 0 "agentlens-web " "" "reload the page" --service agentlens --stack ui

# Unchanged parts stay, whatever installed them.
reset; cp "$new/agentd" $run/; expect 0 "$all" "stop agentlens,start agentlens," "Installed: agentctl agentlens web"
reset; cp "$new/agentd" "$new/agentctl" $run/; expect 0 "$all" "stop agentlens,start agentlens," "Installed: agentlens web" --service agentlens

# Another directory, relative and with a space.
reset; mv "$new" "$HOME/a b"; cd "$HOME"; expect 1 "" "" "has no versions" --from .
expect 1 "" "" "this works: sh .*refresh.sh --from .*/a b$" --stack ui --from "a b"
expect 0 "$all" "$both" Installed --from "a b"
cd /

# Running agents.
export RUNNING=yes
reset; expect 1 "" "" "interrupts 1 running"
ANSWER=y; reset; expect 0 "$all" "$both" Installed
ANSWER=; reset; fitting; expect 0 "agentlens-web " "" Installed --stack ui
unset RUNNING

# agentd removes only what AgentLens has copied.
saved=$HOME/.agents/agentboard/saved-fields.json
reset; echo fox | tee "$HOME/.agents/agentboard/agentd.db" >"$HOME/.agents/agentlens/agentlens.db"
expect 0 "$all" "$both" Installed
[ "$(cat "$UP.saved")" = "receipt fox" ] || wrong "agentd did not get the receipt"
[ ! -e "$saved" ] || wrong "the receipt is left"
reset; echo fox >"$HOME/.agents/agentboard/agentd.db"; expect 1 "" "" "not copied"
grep -q "would lose data. Nothing was changed" "$box/out" || wrong "no explanation"
[ ! -e "$HOME/.agents/backups" ] || wrong "made a backup"
export LATE=yes
reset; expect 1 "" "$both" "a step failed" # It changed after the first check.
unset LATE
reset; rm "$new/agentlens"; fitting; expect 1 "" "" "has no agentlens" --service agentd
reset; rm "$HOME/.agents/agentboard/agentd.db"; expect 0 "$all" "$both" Installed

# Failures. What was stopped starts again.
export FAIL
for FAIL in -v "cp -r $new/web $run/agentlens-web.new"; do reset; expect 1 "" "" "nothing was changed\|not finished"; done
FAIL="mv $run/agentd.new $run/agentd"; reset; expect 1 "" "$both" "a step failed"
FAIL="mv $run/agentlens.new $run/agentlens"; reset; expect 1 "agentd agentctl " "$both" "a step failed"
FAIL="mv $run/agentlens-web.new $run/agentlens-web"; reset; expect 1 "agentd agentctl agentlens " "$both" "previous version"
[ -e $run/agentlens-web/assets/old.js ] || wrong "the old web app is gone"
unset FAIL
expect 0 "$all" "" Installed # A second try completes it.
export CRASH=agentlens
reset; expect 1 "$all" "$both" "agentlens does not run"
unset CRASH

# Mistakes.
reset; fitting; sed -i 's/=[0-9]*$/=9/' $run/versions; expect 1 "" "" "older agentd"
sed 's/^agentlens=.*/agentlens=0/' "$here/versions" >"$new/versions"; rm $run/versions; expect 1 "" "" "do not fit together either"
reset; rm "$new/web/index.html"; expect 1 "" "" "no index.html"
reset; rm "$new/agentctl"; expect 1 "" "" "no agentctl"
expect 1 "" "" "agentd has no web app" --service agentd --stack ui
expect 1 "" "" "is agentd or agentlens" --service launcher
expect 1 "" "" "is ui or backend" --stack web
expect 1 "" "" "needs a value" --service
expect 1 "" "" "unknown argument" everything
expect 1 "" "" "no directory" --from /nowhere
expect 0 "" "" "^Usage" --help

[ $failures = 0 ] || { echo "$failures failures"; exit 1; }
echo "all tests passed"
