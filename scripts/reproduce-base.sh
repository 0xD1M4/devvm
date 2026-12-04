#!/bin/bash
# The weekly check that devvm's own build on this machine gives the newest published base's bytes,
# run on an arm64 Mac and an x86_64 Linux host (docs/content/docs/contributing/tests.md, The weekly
# check of the published base). Its check is the end-to-end tests' reproduce section; this script
# keeps a clone of devvm to run it from, runs it when no other end-to-end run is using this
# machine, and files what it found on devvmhq/devvm with a gh login of its own, DIR/gh.
#   scripts/reproduce-base.sh install
#                               clones devvm into DIR/repo, when it isn't there, and runs `run`
#                               every Monday at 04:17: a launchd agent in your session on macOS
#                               (~/Library/LaunchAgents/dev.devvm.reproduce-base.plist), a systemd
#                               user timer on Linux (devvm-reproduce-base.timer)
#   scripts/reproduce-base.sh uninstall
#                               stops and removes the agent or the timer; DIR stays
#   scripts/reproduce-base.sh run
#                               brings DIR/repo to main and devvm's release tags, then runs that
#                               checkout's own `check`; a fetch or checkout that fails is reported
#                               as a check that didn't finish
#   scripts/reproduce-base.sh check
#                               waits up to a day until no other end-to-end run is using this
#                               machine, runs mise run e2e -- --slot 9 --only reproduce from this
#                               checkout, with no GitHub token in its environment, once more when it
#                               neither passed nor found a difference, then `report`s on it; each
#                               run's log is DIR/logs/<time>.log, and the newest 12 are kept
#   scripts/reproduce-base.sh report WORK LOG
#                               files the run whose sandbox was WORK, a folder of this user's alone,
#                               and whose log is LOG, by what the section left there: a difference,
#                               WORK/reproduce.md, opens the issue "The published base doesn't
#                               reproduce on ARCH", or updates the open one of this login's, and
#                               exits 1; WORK/reproduce-none, nothing to check as the checkout has
#                               no base keys, touches neither issue; WORK/reproduced, every file
#                               the same, closes both, once its serial is no lower than DIR/serial,
#                               the newest one a run passed with, which it then keeps; anything
#                               else, a lower serial among it, opens or updates "The published
#                               base's weekly check didn't finish on ARCH" with the end of LOG, and
#                               exits 1. With DEVVM_E2E_BASE_URL, _KEYS or _CA set, a rehearsal's
#                               own server, it files nothing and prints what it would file; without,
#                               it stops with exit 1 before filing or closing an issue unless
#                               DIR/gh/hosts.yml holds its login's token (--insecure-storage)
# DIR is DEVVM_REPRO_DIR, ~/devvm-reproduce by default, and ARCH this machine's, arm64 or amd64, or
# DEVVM_REPRO_ARCH. The tests set DEVVM_REPRO_GH to a stand-in for gh, DEVVM_REPRO_TMP to a folder
# of their own in place of /tmp, where the end-to-end runs keep their locks and sandboxes, and
# DEVVM_REPRO_HOST and DEVVM_REPRO_USER to the names the log's end leaves out.
set -euo pipefail
umask 077
die() { echo "reproduce-base: $*" >&2; exit 1; }
case ${1:-} in -h | --help) awk 'NR > 1 && !/^#/ { exit } NR > 1 { sub(/^# ?/, ""); print }' "$0"; exit 0 ;; esac
# launchd and systemd start it with a short PATH, so the folders of mise, Lima, git, gh and
# Homebrew's tools go after it, never before what PATH has already.
PATH=$PATH:$HOME/.local/bin:/opt/homebrew/bin:/opt/homebrew/sbin:/usr/local/bin
export PATH
[[ -z ${DEVVM_REPRO_GH+set} || -n $DEVVM_REPRO_GH ]] || die "DEVVM_REPRO_GH is set, but empty"
# gh, or DEVVM_REPRO_GH: the tests' stand-in, so they never reach GitHub.
gh=${DEVVM_REPRO_GH:-gh}
dir=${DEVVM_REPRO_DIR:-$HOME/devvm-reproduce}
repo=devvmhq/devvm
label=dev.devvm.reproduce-base
unit=devvm-reproduce-base
slot=9
tmp=${DEVVM_REPRO_TMP:-/tmp}
[[ $dir == /* && $dir != *[[:space:]]* ]] || die "DEVVM_REPRO_DIR isn't an absolute path without spaces: '$dir'"
[[ $tmp == /* && $tmp != *[[:space:]]* ]] || die "DEVVM_REPRO_TMP isn't an absolute path without spaces: '$tmp'"

# arch: this machine's architecture as devvm names it.
arch() {
  if [[ -n ${DEVVM_REPRO_ARCH:-} ]]; then echo "$DEVVM_REPRO_ARCH"; return; fi
  case $(uname -m) in
    arm64 | aarch64) echo arm64 ;;
    x86_64 | amd64) echo amd64 ;;
    *) die "no published base for $(uname -m)" ;;
  esac
}

# no_tokens: env's options that leave out every token gh reads from its environment, which it
# prefers to any login.
no_tokens=(-u GH_TOKEN -u GITHUB_TOKEN -u GH_ENTERPRISE_TOKEN -u GITHUB_ENTERPRISE_TOKEN)

# gh_ ARGS: gh with the job's own login, DIR/gh, never the one you use yourself, on github.com.
gh_() { env "${no_tokens[@]}" -u GH_HOST GH_CONFIG_DIR="$dir/gh" "$gh" "$@"; }

# has_token: whether the job's login keeps its token in DIR/gh/hosts.yml, as gh auth login
# --insecure-storage does, rather than in the system's keyring, which your own gh login shares.
has_token() { [[ -f $dir/gh/hosts.yml ]] && grep -Eq '^[[:space:]]*oauth_token:[[:space:]]*[^[:space:]]' "$dir/gh/hosts.yml"; }

# login_hint: how to log the job's gh in.
login_hint="GH_CONFIG_DIR=$dir/gh gh auth login --insecure-storage --with-token < TOKEN-FILE, with a token that can only write $repo's issues"

# own_login: stops the run, filing nothing, unless the job's login keeps its token in DIR/gh.
own_login() { has_token || die "its gh login keeps no token in $dir/gh/hosts.yml, so nothing is filed: log it in with $login_hint"; }

# open_issue TITLE: the number of this login's open issue with exactly that title, or nothing, so
# an issue anyone else opens with the title is never the job's.
open_issue() {
  gh_ issue list --repo "$repo" --state open --author @me --search "in:title \"$1\"" --json number,title \
    --jq "map(select(.title == \"$1\")) | .[0].number // empty"
}

# rehearsal: whether the run read a rehearsal's own server, whose results never go on GitHub.
rehearsal() { [[ -n ${DEVVM_E2E_BASE_URL:-}${DEVVM_E2E_BASE_KEYS:-}${DEVVM_E2E_BASE_CA:-} ]]; }

# file_issue TITLE BODY: BODY, a file, as this login's open issue's body with that title, or a new
# issue's; a rehearsal's printed instead.
file_issue() {
  local n
  if rehearsal; then
    echo "reproduce-base: a rehearsal, so nothing is filed; the issue would be \"$1\":"
    cat "$2"
    return
  fi
  own_login
  n=$(open_issue "$1")
  if [[ -n $n ]]; then
    gh_ issue edit "$n" --repo "$repo" --body-file "$2" >/dev/null
    echo "reproduce-base: updated issue $n, $1"
  else
    gh_ issue create --repo "$repo" --title "$1" --body-file "$2" >/dev/null
    echo "reproduce-base: opened an issue, $1"
  fi
}

# close_issue TITLE: closes this login's open issue with that title, if there's one.
close_issue() {
  local n
  if rehearsal; then
    echo "reproduce-base: a rehearsal, so nothing is closed: \"$1\""
    return
  fi
  own_login
  n=$(open_issue "$1")
  [[ -z $n ]] || gh_ issue close "$n" --repo "$repo" --comment "The weekly check passed on $(arch): devvm's own build gave every published file's bytes." >/dev/null
}

# literal NAME: NAME as an extended regular expression, its dots literal; nothing, and false, when it
# has a character no host's or user's name has.
literal() { [[ $1 =~ ^[A-Za-z0-9_.-]+$ ]] && printf '%s' "${1//./\\.}"; }

# scrub: the lines on stdin with the home folder as ~; the machine's name, with its domain, .local or
# neither, and the user's name as <host> and <user> where each is a whole word, so a host named linux
# keeps linux-image and ubuntu.json; and private, shared (100.64/10) and link-local IPv4 addresses as
# <ip>. Each rule runs twice, as a match takes the character before the next one. A name it can't
# match leaves every line out. DEVVM_REPRO_HOST and DEVVM_REPRO_USER stand in for the names in tests.
scrub() {
  local host user short name range groups rules=(-e "s|$HOME|~|g") w='[^A-Za-z0-9_.-]'
  local end="($w|\\.$w|\\.\$|\$)"
  host=${DEVVM_REPRO_HOST:-$(uname -n)}
  user=${DEVVM_REPRO_USER:-$(id -un)}
  short=${host%%.*}
  # Each name, then what it becomes.
  set -- "$host" '<host>' "$short.local" '<host>' "$short" '<host>' "$user" '<user>'
  while (($# > 0)); do
    if ! name=$(literal "$1"); then
      cat > /dev/null
      echo "(The log's lines are left out: this machine's or user's name has characters they can't be scrubbed of.)"
      return
    fi
    rules+=(-e "s/(^|$w)$name$end/\\1$2\\2/g" -e "s/(^|$w)$name$end/\\1$2\\2/g")
    shift 2
  done
  # sed has \1 to \9 alone, so each range is a rule of its own, its end the group after its own.
  for range in '10(\.[0-9]{1,3}){3}' '172\.(1[6-9]|2[0-9]|3[01])(\.[0-9]{1,3}){2}' '192\.168(\.[0-9]{1,3}){2}' \
    '100\.(6[4-9]|[7-9][0-9]|1[01][0-9]|12[0-7])(\.[0-9]{1,3}){2}' '169\.254(\.[0-9]{1,3}){2}'; do
    groups=${range//[^(]/}
    name="s/(^|[^0-9.])$range([^0-9.]|\\.[^0-9]|\\.\$|\$)/\\1<ip>\\$((${#groups} + 2))/g"
    rules+=(-e "$name" -e "$name")
  done
  sed -E "${rules[@]}"
}

# unfinished LOG WHY: files the issue of a check that didn't finish, WHY and LOG's end its body,
# and exits 1.
unfinished() {
  local log=$1 why=$2 a body
  a=$(arch)
  body=$(mktemp "${TMPDIR:-/tmp}/reproduce-base.XXXXXX")
  # Not local: the trap reads it once this has returned.
  report_body=$body
  trap 'rm -f "$report_body"' EXIT
  {
    echo "devvm's weekly check of the published base on a $(uname -s) $a machine didn't finish, so it found no difference, but it didn't check every file either: $why The end of its log:"
    echo
    # Four backticks, and none in the lines, which can't end the block early; only printable ASCII,
    # with the home folder as ~ and the user's and the machine's names and private addresses left out.
    echo '````'
    [[ ! -f $log ]] || tail -n 40 "$log" | cut -c1-300 | LC_ALL=C tr -cd '\11\12\40-\137\141-\176' | scrub
    echo '````'
    echo
    echo "[The weekly check of the published base](https://next.devvm.dev/docs/contributing/tests/#the-weekly-check-of-the-published-base) says how to run it again by hand."
  } > "$body"
  file_issue "The published base's weekly check didn't finish on $a" "$body"
  exit 1
}

# report WORK LOG: files the run.
report() {
  local work=$1 log=$2 a body tag serial floor
  a=$(arch)
  # In /tmp, which any user can write: only a folder of this user's alone is the run's.
  if [[ ! -d $work || -L $work || ! -O $work ]]; then
    unfinished "$log" "its sandbox, $work, isn't a folder of this user's."
  fi
  if [[ -f $work/reproduce.md ]]; then
    body=$(mktemp "${TMPDIR:-/tmp}/reproduce-base.XXXXXX")
    report_body=$body
    trap 'rm -f "$report_body"' EXIT
    { cat "$work/reproduce.md"; echo; echo "The run's log is $(basename "$log") in the check's logs folder on that machine."; } > "$body"
    file_issue "The published base doesn't reproduce on $a" "$body"
    exit 1
  fi
  if [[ -f $work/reproduce-none ]]; then
    # Once a run has passed, main had base keys: losing them would end the check quietly.
    [[ ! -f $dir/serial ]] || unfinished "$log" "main has no base keys, but an earlier run checked base-$(head -c 20 "$dir/serial" | tr -cd 0-9)."
    echo "reproduce-base: nothing to check: $(head -n 1 "$work/reproduce-none" | LC_ALL=C tr -cd '\40-\176')"
    return
  fi
  [[ -f $work/reproduced ]] || unfinished "$log" "it left no result."
  read -r tag _ < "$work/reproduced" || true
  serial=${tag#base-}
  [[ $tag == base-* && $serial =~ ^[1-9][0-9]{13}$ ]] || unfinished "$log" "its result names no base's release."
  floor=0
  [[ ! -f $dir/serial ]] || read -r floor < "$dir/serial" || true
  [[ $floor =~ ^[0-9]+$ ]] || floor=0
  if ((serial < floor)); then
    unfinished "$log" "the newest published base it read, $tag, is older than base-$floor, which an earlier run checked, so the index was rolled back."
  fi
  close_issue "The published base doesn't reproduce on $a"
  close_issue "The published base's weekly check didn't finish on $a"
  rehearsal || echo "$serial" > "$dir/serial"
  echo "reproduce-base: the published base, $tag, reproduces on $a"
}

# busy: whether another end-to-end run uses this machine, by a slot's lock that a live process
# holds (a symlink to its pid).
busy() {
  local l pid
  for l in "$tmp"/devvm-go-e2e*.lock; do
    # Only this user's own runs: another user's link could stall the job. The link's own owner, as
    # find doesn't follow it; -O would follow it to the pid, a file that isn't there.
    [[ -L $l && -n $(find "$l" -maxdepth 0 -user "$(id -u)") ]] || continue
    pid=$(readlink "$l")
    [[ $pid =~ ^[0-9]+$ ]] && kill -0 "$pid" 2>/dev/null && return 0
  done
  return 1
}

# check: the run from this checkout.
check() {
  local root work log n=0 try logs
  root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  work=$tmp/devvm-go-e2e-$slot
  mkdir -p "$dir/logs"
  log=$dir/logs/$(date -u +%Y%m%dT%H%M%SZ).log
  while busy; do
    n=$((n + 1))
    ((n <= 288)) || unfinished "$log" "other end-to-end runs used this machine for a day."
    sleep 300
  done
  # In /tmp, which any user can write: never clear results in a folder of another user's.
  if [[ -e $work || -L $work ]] && [[ ! -d $work || -L $work || ! -O $work ]]; then
    unfinished "$log" "its sandbox, $work, isn't a folder of this user's."
  fi
  cd "$root"
  mise trust -q "$root/mise.toml" >> "$log" 2>&1 || true
  for try in 1 2; do
    echo "reproduce-base: run $try of $(git rev-parse HEAD) at $(date -u +%Y-%m-%dT%H:%M:%SZ)" >> "$log"
    # A result an earlier run left would read as this one's.
    rm -f "$work/summary" "$work/reproduce.md" "$work/reproduced" "$work/reproduce-none"
    # main's code runs here unattended, so no GitHub token is in its environment; it can still
    # reach any credential this user has, DIR/gh's among them (tests.md).
    env "${no_tokens[@]}" -u GH_CONFIG_DIR mise run e2e -- --slot "$slot" --only reproduce >> "$log" 2>&1 || true
    if [[ -f $work/reproduced || -f $work/reproduce.md || -f $work/reproduce-none ]]; then
      break
    fi
  done
  # The newest 12 logs stay: their names are their times, so the glob's order is theirs.
  logs=("$dir"/logs/*.log)
  if ((${#logs[@]} > 12)); then rm -f "${logs[@]:0:${#logs[@]}-12}"; fi
  report "$work" "$log"
}

# run: the clone brought to main and the release tags, then its own check.
run() {
  local log
  [[ -d $dir/repo/.git ]] || die "no clone of devvm in $dir/repo: scripts/reproduce-base.sh install makes one"
  mkdir -p "$dir/logs"
  log=$dir/logs/$(date -u +%Y%m%dT%H%M%SZ)-update.log
  if ! { git -C "$dir/repo" fetch -q --prune --force origin '+refs/heads/main:refs/remotes/origin/main' '+refs/tags/v*:refs/tags/v*' &&
    git -C "$dir/repo" checkout -q --detach refs/remotes/origin/main; } > "$log" 2>&1; then
    unfinished "$log" "its clone couldn't be brought to main."
  fi
  rm -f "$log"
  exec bash "$dir/repo/scripts/reproduce-base.sh" check
}

# install: the clone, and the agent or the timer that runs it weekly.
install() {
  local script=$dir/repo/scripts/reproduce-base.sh plist units
  mkdir -p "$dir"
  [[ -d $dir/repo/.git ]] || git clone -q "https://github.com/$repo.git" "$dir/repo"
  case $(uname -s) in
    Darwin)
      plist=$HOME/Library/LaunchAgents/$label.plist
      mkdir -p "$(dirname "$plist")"
      rm -f "$plist"
      plutil -create xml1 "$plist"
      plutil -insert Label -string "$label" "$plist"
      plutil -insert ProgramArguments -array "$plist"
      plutil -insert ProgramArguments.0 -string /bin/bash "$plist"
      plutil -insert ProgramArguments.1 -string "$script" "$plist"
      plutil -insert ProgramArguments.2 -string run "$plist"
      plutil -insert StartCalendarInterval -dictionary "$plist"
      plutil -insert StartCalendarInterval.Weekday -integer 1 "$plist"
      plutil -insert StartCalendarInterval.Hour -integer 4 "$plist"
      plutil -insert StartCalendarInterval.Minute -integer 17 "$plist"
      plutil -insert EnvironmentVariables -dictionary "$plist"
      plutil -insert EnvironmentVariables.DEVVM_REPRO_DIR -string "$dir" "$plist"
      plutil -insert StandardOutPath -string "$dir/launchd.log" "$plist"
      plutil -insert StandardErrorPath -string "$dir/launchd.log" "$plist"
      launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
      launchctl bootstrap "gui/$(id -u)" "$plist"
      echo "reproduce-base: $plist runs it every Monday at 04:17"
      ;;
    Linux)
      units=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user
      mkdir -p "$units"
      printf '%s\n' '[Unit]' "Description=devvm's weekly check of the published base" '' '[Service]' 'Type=oneshot' \
        "Environment=DEVVM_REPRO_DIR=$dir" "ExecStart=/bin/bash $script run" 'TimeoutStartSec=36h' > "$units/$unit.service"
      printf '%s\n' '[Unit]' "Description=devvm's weekly check of the published base" '' '[Timer]' \
        'OnCalendar=Mon *-*-* 04:17:00' 'Persistent=true' '' '[Install]' 'WantedBy=timers.target' > "$units/$unit.timer"
      systemctl --user daemon-reload
      systemctl --user enable --now "$unit.timer"
      echo "reproduce-base: $unit.timer runs it every Monday at 04:17; loginctl enable-linger $(id -un) runs it while you're logged out"
      ;;
    *) die "no scheduler for $(uname -s)" ;;
  esac
  # --insecure-storage keeps the token in DIR/gh alone: the system's keyring is shared with your
  # own gh login.
  has_token || echo "reproduce-base: log its gh in with $login_hint"
}

# uninstall: the agent or the timer stopped and removed.
uninstall() {
  local units
  case $(uname -s) in
    Darwin)
      launchctl bootout "gui/$(id -u)/$label" 2>/dev/null || true
      rm -f "$HOME/Library/LaunchAgents/$label.plist"
      ;;
    Linux)
      units=${XDG_CONFIG_HOME:-$HOME/.config}/systemd/user
      systemctl --user disable --now "$unit.timer" 2>/dev/null || true
      rm -f "$units/$unit.service" "$units/$unit.timer"
      systemctl --user daemon-reload
      ;;
    *) die "no scheduler for $(uname -s)" ;;
  esac
}

case ${1:-} in
  install | uninstall | run | check)
    [[ $# == 1 ]] || die "$1 takes no arguments"
    "$1" ;;
  report)
    [[ $# == 3 ]] || die "report needs the run's sandbox and its log: report WORK LOG"
    report "$2" "$3" ;;
  *) die "unknown command '${1:-}' (install, uninstall, run, check, report WORK LOG)" ;;
esac
