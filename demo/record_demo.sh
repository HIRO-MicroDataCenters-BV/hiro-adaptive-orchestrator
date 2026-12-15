#!/bin/bash
# demo/record_demo.sh
#
# Records rebalance scenarios for a presentation: four tmux panes, saved by asciinema.
#
#   Scenarios: what runs              │ OrchestrationProfile status: each decision
#   ──────────────────────────────────┼──────────────────────────────────────────────
#   Pods: where they run, their size  │ AI Decision Service answers, from its log
#
# The scenarios come from demo_rebalance_with_ai_decision_service.sh, run with --auto in the top-left pane.
# Needs: brew install tmux asciinema; video films with macOS's own screencapture
#
# Usage:
#   demo/record_demo.sh healthy                       # record → demo/recordings/healthy.cast, or healthy_fail.cast
#   demo/record_demo.sh live healthy                  # the same screen, nothing saved
#   demo/record_demo.sh status | pods | decisions     # one pane on its own
#   asciinema play -i 2 demo/recordings/healthy.cast  # play back: waits cut to 2s, space pauses
#   demo/record_demo.sh video healthy idle            # film each playback, full screen → $VIDEO_DIR/healthy.mov
#
# Config (environment):
#   PROFILES       profiles the status pane shows   (default: orchestrationprofile-1 orchestrationprofile-2)
#   POD_SELECTOR   pods the pods pane shows         (default: app in (nginx-1,nginx-2))
#   AI_DEPLOYMENT  AI Decision Service deployment   (default: ai-decision-service)
#   LEAD_SECONDS   wait before the scenarios        (default: 3)
#   HOLD_SECONDS   wait after them, to show the end (default: 15)
#   VIDEO_DIR      where video saves its files      (default: demo/recordings/video)

set -euo pipefail

SCRIPT_DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
source "$SCRIPT_DIR/lib/demo_common.sh" # NAMESPACE, APP_NAMESPACE

SELF=$0 # as typed, so a recording never shows your home directory
DEMO="$(dirname "$0")/demo_rebalance_with_ai_decision_service.sh"
SESSION=hiro-demo
STATUS_FILE=${TMPDIR:-/tmp}/$SESSION.status # the scenarios' exit code, so record can name a failed recording
PROFILES=${PROFILES:-orchestrationprofile-1 orchestrationprofile-2}
POD_SELECTOR=${POD_SELECTOR:-app in (nginx-1,nginx-2)}
AI_DEPLOYMENT=${AI_DEPLOYMENT:-ai-decision-service}
LEAD_SECONDS=${LEAD_SECONDS:-3}
HOLD_SECONDS=${HOLD_SECONDS:-15}
VIDEO_DIR=${VIDEO_DIR:-$SCRIPT_DIR/recordings/video}
# Panes show only what happens after they open, so an earlier scenario's lines never mix in.
START=$(date -u +%FT%TZ)

# The pane's width, so long lines wrap at a space, at any terminal size.
pane_width() {
  local width
  width=$( (stty size </dev/tty) 2>/dev/null | awk '{print $2}')
  echo "${width:-200}"
}

# Colors who decided and how it ended, and the commands; nothing is faint, so it reads on any theme.
colorize() {
  sed -l -E $'s/(model|Enacted)/\e[32m&\e[0m/g; s/(fallback|Deferred|Rejected)/\e[33m&\e[0m/g; s/rules/\e[34m&\e[0m/g; s/(Failed|Escalated|no running pod)/\e[31m&\e[0m/g; s/^\\$ .*/\e[36m&\e[0m/'
}

# Redraws a pane every 3 seconds; the output is built first, so the screen is blank only for a moment.
every_3s() {
  local frame
  while true; do
    frame=$("$@" 2>&1 | fold -s -w "$(pane_width)" | colorize || true)
    printf '\033[H\033[2J%s\n' "$frame"
    sleep 3
  done
}

# Per profile: its state, then its decisions since the pane opened (trigger, decision, who decided, outcome, why).
status_pane() {
  local profile
  echo "OrchestrationProfile status   $(date -u +%T) UTC   decisions since ${START:11:8}"
  for profile in $PROFILES; do
    echo
    echo "\$ kubectl get orchestrationprofile $profile   (.status.rebalancingStatus)"
    kubectl get orchestrationprofile "$profile" \
      -o jsonpath='app {.spec.applicationRef.name}   state {.status.rebalancingStatus.state}{"\n"}'
    {
      printf 'AT\tTRIGGER\tDECISION\tBY\tOUTCOME\tTIMES\tWHY\n'
      kubectl get orchestrationprofile "$profile" -o jsonpath='{range .status.rebalancingStatus.history[*]}{.at}{"\t"}{.trigger}{"\t"}{.action}{"\t"}{.decidedBy}{"\t"}{.outcome}{"\t"}{.count}{"\t"}{.message}{"\n"}{end}' \
        | awk -F'\t' -v start="$START" '$1 >= start' | head -4
    } | sed -E 's/[0-9-]{10}T([0-9:]{8})Z/\1/g' \
      | awk -F'\t' -v OFS='\t' '{ for (i = 1; i <= NF; i++) if ($i == "") $i = "-"; print }' | column -t -s $'\t'
  done
}

pods_pane() {
  echo "Pods   $(date -u +%T) UTC"
  echo
  echo "\$ kubectl get pods -n $APP_NAMESPACE -l '$POD_SELECTOR' -o custom-columns=..."
  kubectl get pods -n "$APP_NAMESPACE" -l "$POD_SELECTOR" -o custom-columns='POD:.metadata.name,STATUS:.status.phase,NODE:.spec.nodeName,CPU:.spec.containers[0].resources.requests.cpu,MEMORY:.spec.containers[0].resources.limits.memory,RESTARTS:.status.containerStatuses[0].restartCount'
}

# subject_of <requestId> <flow>: placement's requestId is the pod's UID; rebalance's is the cycle's decisionId in a profile's status.
subject_of() {
  if [ "$2" = placement ]; then
    kubectl get pods -A -o jsonpath="{.items[?(@.metadata.uid==\"$1\")].metadata.name}" 2>/dev/null || true
  else
    kubectl get orchestrationprofile -A \
      -o jsonpath="{.items[?(@.status.rebalancingStatus.decisionId==\"$1\")].spec.applicationRef.name}" 2>/dev/null || true
  fi
}

# One line per answer, with the pod or app it's about. When the service goes down the log stops: say so, then follow the new pod.
decisions_pane() {
  local width
  width=$(pane_width)
  echo "AI Decision Service answers (UTC)   since ${START:11:8}"
  echo "\$ kubectl logs -f deployment/$AI_DEPLOYMENT -n $NAMESPACE | grep 'Decision made'" | colorize
  echo
  while true; do
    kubectl logs -f "deployment/$AI_DEPLOYMENT" -n "$NAMESPACE" --tail=0 2>/dev/null \
      | grep --line-buffered '"msg":"Decision made"' \
      | jq -r --unbuffered '
          .response as $r
          | (if $r.nodeScores then "best node " + ($r.nodeScores | max_by(.score) | .nodeName)
             else $r.action
               + (if $r.targetNode then " \($r.podName) to \($r.targetNode)" else "" end)
               + (if $r.targetReplicas then " to \($r.targetReplicas) pods" else "" end)
               + (if $r.targetCpu then " cpu \($r.targetCpu)" else "" end)
               + (if $r.targetMemory then " memory \($r.targetMemory)" else "" end)
             end) as $what
          | [.requestId, .flow, .time[11:19], "by \(.decidedBy): \($what). \($r.reason // "")"] | @tsv' \
      | while IFS=$'\t' read -r id flow at text; do
          echo "$at $flow $(subject_of "$id" "$flow") $text"
        done | colorize | fold -s -w "$width" || true
    echo "$(date -u +%T) AI Decision Service: no running pod" | colorize
    until kubectl logs "deployment/$AI_DEPLOYMENT" -n "$NAMESPACE" --tail=0 >/dev/null 2>&1; do sleep 3; done
  done
}

# Opens the four panes; the top-left one runs the scenarios, then the window closes, which ends a recording.
open_panes() {
  local runner right
  command -v tmux >/dev/null || { echo "tmux not found. Install it: brew install tmux" >&2; exit 1; }
  # Refuses instead of closing it: an open session may be a recording in progress.
  if tmux has-session -t "$SESSION" 2>/dev/null; then
    echo "A demo is already running in tmux session $SESSION. Close it first: tmux kill-session -t $SESSION" >&2
    exit 1
  fi
  runner=$(tmux new-session -d -s "$SESSION" -x "$(tput cols)" -y "$(tput lines)" -P -F '#{pane_id}' \
    "sleep $LEAD_SECONDS; '$DEMO' --auto $*; echo \$? > '$STATUS_FILE'; sleep $HOLD_SECONDS; tmux kill-session -t $SESSION")
  tmux set-option -w -t "$SESSION" pane-border-status top >/dev/null
  tmux select-pane -t "$runner" -T "Scenarios: what runs"
  right=$(tmux split-window -h -t "$runner" -P -F '#{pane_id}' "'$SELF' status")
  tmux select-pane -t "$right" -T "OrchestrationProfile status: each decision"
  tmux select-pane -t "$(tmux split-window -v -t "$right" -P -F '#{pane_id}' "'$SELF' decisions")" -T "AI Decision Service answers"
  tmux select-pane -t "$(tmux split-window -v -t "$runner" -P -F '#{pane_id}' "'$SELF' pods")" -T "Pods"
  env -u TMUX tmux attach -t "$SESSION"
}

record() {
  local file
  command -v asciinema >/dev/null || { echo "asciinema not found. Install it: brew install asciinema" >&2; exit 1; }
  mkdir -p "$SCRIPT_DIR/recordings"
  file="$SCRIPT_DIR/recordings/$(IFS=-; echo "$*").cast"
  rm -f "${file%.cast}_fail.cast" "$STATUS_FILE"
  asciinema rec --overwrite -c "'$SELF' live $*" "$file" || true
  # No exit code means the run was cut short, which counts as a failure too.
  if [ "$(cat "$STATUS_FILE" 2>/dev/null)" != 0 ]; then
    mv "$file" "${file%.cast}_fail.cast"
    file=${file%.cast}_fail.cast
  fi
  echo "Saved $file. Play it: asciinema play -i 2 $file"
}

# playback_seconds <cast>: how long asciinema play -i 2 takes: the waits between events, each cut to 2s, added up.
playback_seconds() {
  jq -s '[.[1:][] | [.[0], 2] | min] | add | ceil' "$1"
}

# fits_terminal <cast>: fails, saying why, when this terminal is smaller than the one the recording was made at.
fits_terminal() {
  local cols rows height width
  read -r cols rows < <(head -1 "$1" | jq -r '"\(.term.cols // .width) \(.term.rows // .height)"')
  read -r height width < <( (stty size </dev/tty) 2>/dev/null || echo 0 0) # the terminal itself, whatever is redirected
  if [ "$width" -lt "$cols" ] || [ "$height" -lt "$rows" ]; then
    echo "$1 was recorded at ${cols}x${rows}, but this terminal is ${width}x${height}." \
      "Go full screen, then press Cmd and minus until it fits." >&2
    return 1
  fi
}

# film_playback <cast> <out>: films the main screen while the recording plays; fails when no video was saved.
film_playback() {
  local seconds filming
  seconds=$(($(playback_seconds "$1") + 4)) # 2s before the playback and 2s after it
  rm -f "$2" # so an old video can't pass for a new one
  clear
  screencapture -x -v -V "$seconds" "$2" &
  filming=$!
  sleep 2 # the capture takes a moment to start
  asciinema play -i 2 "$1"
  wait "$filming" || true
  [ -s "$2" ]
}

# video <names>: films each recording's playback into $VIDEO_DIR.
video() {
  local name cast
  command -v screencapture >/dev/null || { echo "video needs macOS: it films with screencapture" >&2; exit 1; }
  mkdir -p "$VIDEO_DIR"
  for name in "$@"; do
    cast="$SCRIPT_DIR/recordings/$name.cast"
    [ -f "$cast" ] || { echo "No recording $cast. Make it: $SELF $name" >&2; exit 1; }
    fits_terminal "$cast" || exit 1
    film_playback "$cast" "$VIDEO_DIR/$name.mov" || { echo "No video was saved for $name" >&2; exit 1; }
    echo "Saved $VIDEO_DIR/$name.mov"
  done
}

case "${1:-}" in
  status) every_3s status_pane ;;
  pods) every_3s pods_pane ;;
  decisions) decisions_pane ;;
  live) shift; open_panes "$@" ;;
  video) shift; video "$@" ;;
  "" | -h | --help | help) sed -n '2,/^$/p' "$0" ;;
  *) record "$@" ;;
esac
