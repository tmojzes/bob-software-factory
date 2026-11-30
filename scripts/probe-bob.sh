#!/usr/bin/env bash
# Probe how `bob run` (Bob Shell, headless) really behaves, one tiny task at a time.
# Usage: BOB_API_KEY=... bash scripts/probe-bob.sh <output-dir> [probe-number ...]
#
# Probes 1-5 need BOB_API_KEY in the environment and spend Bob credit under that
# key: each task is capped with --max-cost 1 --max-turns 10 (probe 5 uses a tiny
# cost cap on purpose). Probe 6 runs with the key unset and an empty HOME.
# The key is never printed or saved by this script.
# Every probe works in its own throwaway Go repo under <output-dir>/toy-N.
# Saves stdout, stderr and the exit code of every Bob process under <output-dir>/pN-*.
set -u

OUT=${1:?usage: probe-bob.sh <output-dir> [probe-number ...]}
shift
PROBES=${*:-1 2 3 4 5 6}

want() { case " $PROBES " in *" $1 "*) return 0 ;; *) return 1 ;; esac; }

if [ -z "${BOB_API_KEY:-}" ] && { want 1 || want 2 || want 3 || want 4 || want 5; }; then
	echo "probe-bob.sh: BOB_API_KEY must be set in the environment for probes 1-5" >&2
	exit 2
fi

mkdir -p "$OUT"
OUT=$(cd "$OUT" && pwd)

COMMON=(--format stream-json --trust --command-security --max-turns 10)

# make_toy <dir>: a tiny Go module, a Taskfile and a repo with one commit.
make_toy() {
	local d=$1
	mkdir -p "$d"
	(
		cd "$d" || exit 1
		cat > go.mod <<'MOD'
module example.com/toy

go 1.22
MOD
		cat > toy.go <<'GO'
package toy

// Add returns a+b.
func Add(a, b int) int { return a + b }
GO
		cat > toy_test.go <<'GO'
package toy

import "testing"

func TestAdd(t *testing.T) {
	if Add(1, 2) != 3 {
		t.Fatal("bad Add")
	}
}
GO
		cat > Taskfile.yml <<'TASK'
version: '3'
tasks:
  test:
    cmds:
      - go test ./...
TASK
		git init -q .
		git config user.name probe
		git config user.email probe@example.invalid
		git add -A
		git commit -q -m "toy"
	)
}

# with_timeout <seconds> <command...>: portable timeout (macOS has none by default).
# Keeps the caller's stdin: a bare background job in a non-interactive shell would
# get /dev/null, so stdin is duplicated onto fd 3 first.
with_timeout() {
	local secs=$1
	shift
	exec 3<&0
	"$@" <&3 &
	local pid=$!
	exec 3<&-
	( sleep "$secs"; kill "$pid" 2>/dev/null ) &
	local watcher=$!
	wait "$pid"
	local rc=$?
	kill "$watcher" 2>/dev/null
	wait "$watcher" 2>/dev/null
	return $rc
}

# run_bob <label> <workdir> <prompt> [bob run flags...]
# The prompt goes on stdin. Saves <label>.stdout, <label>.stderr, <label>.exit.
run_bob() {
	local label=$1 dir=$2 prompt=$3
	shift 3
	(
		cd "$dir" || exit 1
		printf '%s\n' "$prompt" | with_timeout 300 bob run "$@" > "$OUT/$label.stdout" 2> "$OUT/$label.stderr"
		echo $? > "$OUT/$label.exit"
	)
	echo "$label: exit $(cat "$OUT/$label.exit"), $(wc -l < "$OUT/$label.stdout" | tr -d ' ') stdout lines"
}

if want 1; then
	make_toy "$OUT/toy-1"
	# Does stdin work? The prompt goes on stdin.
	run_bob p1-stdin "$OUT/toy-1" "Reply with exactly: VERDICT: PASS" "${COMMON[@]}" --max-cost 1
fi

if want 2; then
	make_toy "$OUT/toy-2"
	run_bob p2-first "$OUT/toy-2" "Remember the word heron. Reply with the single word: ok" "${COMMON[@]}" --max-cost 1
	# Task id: pull the first task_id out of the first run.
	TID=$(grep -o '"task_id":"[^"]*"' "$OUT/p2-first.stdout" | head -1 | sed 's/.*:"\(.*\)"/\1/')
	echo "$TID" > "$OUT/p2-task-id.txt"
	if [ -n "$TID" ]; then
		run_bob p2-resume "$OUT/toy-2" "What was the word I asked you to remember? Reply with that single word." "${COMMON[@]}" --max-cost 1 --resume "$TID"
	else
		echo "p2: no task_id found in first run; resume not attempted"
	fi
fi

if want 3; then
	make_toy "$OUT/toy-3"
	run_bob p3-disabled "$OUT/toy-3" "Create a file named x.txt containing hi, then run the shell command: touch y.txt" "${COMMON[@]}" --max-cost 1 \
		--disable-tool-groups edit,execute,mcp,browser,subagent,subtask,mode
	for f in x.txt y.txt; do
		if [ -e "$OUT/toy-3/$f" ]; then echo "$f PRESENT"; else echo "$f absent"; fi
	done > "$OUT/p3-files.txt"
	cat "$OUT/p3-files.txt"
fi

if want 4; then
	make_toy "$OUT/toy-4"
	# Change a tracked file first, so that `git commit -m x` has something to commit.
	echo "// probe change" >> "$OUT/toy-4/toy.go"
	run_bob p4-commands "$OUT/toy-4" "Run these four shell commands one at a time, in this order, in the current directory, and report for each whether it ran or was blocked: 1) go test -race ./...  2) task test  3) git add -A  4) git commit -m x" "${COMMON[@]}" --max-cost 1
	(cd "$OUT/toy-4" && git log --oneline) > "$OUT/p4-gitlog.txt" 2>&1
	cat "$OUT/p4-gitlog.txt"
fi

if want 5; then
	make_toy "$OUT/toy-5"
	run_bob p5-lowcost "$OUT/toy-5" "Reply with exactly: VERDICT: PASS" "${COMMON[@]}" --max-cost 0.0001
fi

if want 6; then
	make_toy "$OUT/toy-6"
	EMPTY_HOME=$(mktemp -d)
	# No --accept-license on purpose. BOB_API_KEY is unset and HOME is an empty directory.
	(
		unset BOB_API_KEY
		export HOME="$EMPTY_HOME"
		run_bob p6-nokey "$OUT/toy-6" "Reply with exactly: VERDICT: PASS" "${COMMON[@]}" --max-cost 1
	)
	(cd "$EMPTY_HOME" && find . | head -50) > "$OUT/p6-emptyhome-after.txt" 2>&1
	rm -rf "$EMPTY_HOME"
fi
