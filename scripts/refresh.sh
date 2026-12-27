#!/bin/sh
# Installs a new version of Agentboard and AgentLens, or of one part. See --help.
set -eu

run=/opt/apps/runtime
state=$HOME/.agents
release=$state/workspaces/pf003/release
self=$0
saved=$state/agentboard/saved-fields.json

usage() {
	cat <<EOF
Usage: sh $self [--service agentd|agentlens] [--stack ui|backend] [--from DIR]

Installs the new version from DIR and restarts only what has changed.

  (nothing)                            everything
  --service agentd                     agentd and agentctl; interrupts agents
  --service agentlens                  the AgentLens server and web app
  --service agentlens --stack backend  the AgentLens server
  --stack ui                           the web app; nothing restarts
  --stack backend                      agentd, agentctl and the AgentLens server

DIR has agentd, agentctl, agentlens, web/ and versions, which says what fits
together. It is $release by default.
What is replaced goes to $state/backups first.
EOF
}

fail() {
	echo "refresh: $*" >&2
	exit 1
}

# level FILE KEY prints a number from a versions file, or 0 when it is not there.
level() {
	value=
	[ ! -f "$1" ] || value=$(sed -n "s/^$2=\([0-9][0-9]*\)[[:space:]]*\$/\1/p" "$1")
	echo "${value:-0}"
}

# The parts are agentd (with agentctl), agentlens and web.
source_of() { echo "$release/$1"; }
target_of() { if [ "$1" = web ]; then echo $run/agentlens-web; else echo "$run/$1"; fi; }

has() { # has LIST WORD
	case " $1 " in *" $2 "*) return 0 ;; esac
	return 1
}

same() { [ -e "$(target_of "$1")" ] && diff -rq "$(source_of "$1")" "$(target_of "$1")" >/dev/null 2>&1; }

# after PARTS KEY prints the number that holds once PARTS are installed.
after() {
	part=${2%%_*}
	if has "$1 $current" "$part"; then level "$release/versions" "$2"; else level $run/versions "$2"; fi
}

fits() {
	[ "$(after "$1" agentd)" -ge "$(after "$1" agentlens_needs_agentd)" ] &&
		[ "$(after "$1" agentlens)" -ge "$(after "$1" agentd_needs_agentlens)" ] &&
		[ "$(after "$1" agentlens)" -ge "$(after "$1" web_needs_agentlens)" ]
}

# check_fit refuses parts that would not work with the ones that stay.
check_fit() {
	for part in agentd agentlens; do
		if has "$parts" $part && [ "$(level "$release/versions" $part)" -lt "$(level $run/versions $part)" ]; then
			fail "$release has an older $part than the installed one, which may not be able to read its database any more. Nothing was changed."
		fi
	done
	if fits "$parts"; then return; fi
	echo "refresh: the new $(echo "$parts" | sed 's/ / and /g') would not work with the other installed parts. Nothing was changed." >&2
	from=
	[ "$release" = "$default" ] || from=" --from $release"
	while IFS=: read -r set options; do
		wider=yes
		for part in $parts; do has "$set" "$part" || wider=no; done
		if [ $wider = yes ] && fits "$set"; then
			fail "this works: sh $self$options$from"
		fi
	done <<-EOF
		agentlens web: --service agentlens
		agentd agentlens: --stack backend
		agentd agentlens web:
	EOF
	fail "the parts in $release do not fit together either."
}

# check_saved FILE writes to FILE what AgentLens has copied from agentd, and fails if the
# new agentd would remove something else from its database. It changes no database.
check_saved() {
	[ -f "$state/agentboard/agentd.db" ] || return 0
	(umask 077; "$release/agentlens" saved-fields -db "$state/agentlens/agentlens.db" >"$1") &&
		"$release/agentd" -db "$state/agentboard/agentd.db" -check "$1"
}

confirm_interruption() {
	systemctl --user -q is-active agentd || return 0
	list=$($run/agentctl list --json) || fail "agentd does not answer, so running agents cannot be listed. Nothing was changed."
	# Only agents have a state; a description cannot contain a bare quote.
	running=$(echo "$list" | grep -o '"state": *"AGENT_STATE_RUNNING"' | wc -l)
	[ "$running" -gt 0 ] || return 0
	printf 'This interrupts %s running agent(s). Go on? [y/N] ' "$running"
	read -r answer || answer=
	case $answer in y | Y | yes) ;; *) fail "nothing was changed." ;; esac
}

stopped=
backup=
finish() {
	code=$?
	trap - EXIT INT TERM HUP
	[ $code -ne 0 ] || return 0
	for file in $files; do
		target=$(target_of "$file")
		if [ ! -e "$target" ] && [ -e "$target.old" ]; then sudo -n mv "$target.old" "$target" || true; fi
		sudo -n rm -rf "$target.new" "$target.old" || true
	done
	if [ -n "$stopped" ]; then
		echo "refresh: a step failed. Starting$stopped again." >&2
		systemctl --user start $stopped || true
	fi
	echo "refresh: not finished. The previous version is in $backup" >&2
	exit $code
}

main() {
	service= stack= default=$release
	while [ $# -gt 0 ]; do
		case $1 in
		-h | --help) usage; exit ;;
		--service | --stack | --from) [ $# -ge 2 ] || fail "$1 needs a value. See --help." ;;
		*) fail "unknown argument $1. See --help." ;;
		esac
		case $1 in
		--service) service=$2 ;;
		--stack) stack=$2 ;;
		--from) release=$(cd "$2" && pwd) || fail "there is no directory $2" ;;
		esac
		shift 2
	done
	case $service/$stack in
	/) parts="agentd agentlens web" ;;
	agentd/ | agentd/backend) parts=agentd ;;
	agentlens/) parts="agentlens web" ;;
	agentlens/backend) parts=agentlens ;;
	/ui | agentlens/ui) parts=web ;;
	/backend) parts="agentd agentlens" ;;
	agentd/ui) fail "agentd has no web app. See --help." ;;
	*) fail "--service is agentd or agentlens, and --stack is ui or backend. See --help." ;;
	esac

	for file in versions $parts; do
		[ -e "$release/$file" ] || fail "$release has no $file"
	done
	if has "$parts" agentd; then [ -e "$release/agentctl" ] || fail "$release has no agentctl"; fi
	if has "$parts" web; then [ -e "$release/web/index.html" ] || fail "$release/web has no index.html"; fi

	# Leave out what is installed already. An unchanged part counts as the
	# release's one, also if it was installed by other means.
	current= files= restart=
	if same agentd && same agentctl; then current=agentd; fi
	for part in agentlens web; do if same $part; then current="$current $part"; fi; done
	for part in $parts; do
		if has "$current" "$part"; then echo "$part is already up to date."; fi
	done
	for file in $(echo "$parts" | sed 's/agentd/agentd agentctl/'); do
		if ! same "$file"; then files="$files $file"; fi
	done
	[ -n "$files" ] || { echo "Nothing to do."; exit; }
	check_fit
	if has "$files" agentd; then
		restart=" agentd"
		[ -e "$release/agentlens" ] || fail "$release has no agentlens, which says what it has copied from agentd"
		copied=$(mktemp)
		if check_saved "$copied"; then rm -f "$copied"; else
			rm -f "$copied"
			fail "the new agentd would lose data. Nothing was changed."
		fi
		confirm_interruption
	fi
	if has "$files" agentlens; then restart="$restart agentlens"; fi

	sudo -v || fail "nothing was changed."
	backup=$state/backups/$(date +%Y%m%d-%H%M%S)
	trap finish EXIT
	trap 'exit 130' INT TERM HUP
	(umask 077; mkdir -p "$backup/programs" "$backup/data")
	# Everything slow comes before the services stop.
	for file in $files; do
		target=$(target_of "$file")
		[ ! -e "$target" ] || cp -r "$target" "$backup/programs/$file"
		sudo rm -rf "$target.new" "$target.old"
		sudo cp -r "$(source_of "$file")" "$target.new"
		sudo chown -R root:root "$target.new"
		sudo chmod -R u=rwX,go=rX "$target.new"
		[ "$file" = web ] || sudo chmod 755 "$target.new"
	done
	[ ! -f $run/versions ] || cp $run/versions "$backup/programs/"
	merged=$(for key in agentd agentlens agentd_needs_agentlens agentlens_needs_agentd web_needs_agentlens; do
		echo "$key=$(after "$parts" $key)"
	done)

	if [ -n "$restart" ]; then
		stopped=$restart
		systemctl --user stop $restart
		for service in $restart; do
			data=$service
			[ "$service" != agentd ] || data=agentboard
			[ ! -d "$state/$data" ] || cp -r --reflink=auto "$state/$data" "$backup/data/"
		done
		# Again, now that nothing changes any more. agentd reads the file when it starts.
		if has "$files" agentd; then check_saved "$saved"; fi
	fi
	# In the order agentd, agentlens, web: each still runs with an older next one, so
	# after stopping halfway the services start, and a second try completes it.
	for file in $files; do
		target=$(target_of "$file")
		if [ "$file" = web ] && [ -e "$target" ]; then sudo mv "$target" "$target.old"; fi # mv cannot replace a directory.
		sudo mv "$target.new" "$target"
		sudo rm -rf "$target.old"
	done
	echo "$merged" | sudo tee $run/versions >/dev/null
	if [ -n "$restart" ]; then
		systemctl --user start $restart
		stopped=
		sleep 2
		for service in $restart; do
			systemctl --user -q is-active "$service" ||
				{ echo "refresh: $service does not run. See: journalctl --user -u $service" >&2; exit 1; }
		done
		rm -f "$saved"
	fi
	echo "Installed:$files. Restarted:${restart:- nothing}."
	echo "The previous version is in $backup"
	if has "$files" web; then echo "Now reload the page in your browser."; fi
}

main "$@"
