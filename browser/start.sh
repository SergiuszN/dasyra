#!/bin/bash
# Runs headless Chrome only while someone uses it. A small listener waits on :9222, the first connection starts
# Chrome, and it is stopped after IDLE_SECONDS without connections: a few pages a day don't need a browser all day.
idle=${IDLE_SECONDS:-60}
used=/tmp/chrome.used pid=/tmp/chrome.pid lock=/tmp/chrome.lock

up() { (exec 3<>/dev/tcp/127.0.0.1/9223) 2>/dev/null; }

# One connection: start Chrome when it is down, then pass the bytes through
if [[ $1 == connect ]]; then
  exec 9>"$lock"
  flock 9
  touch "$used"
  if ! up; then
    echo "Chrome starts" >&2
    setsid /headless-shell/headless-shell --no-sandbox --use-gl=angle --use-angle=swiftshader \
      --remote-debugging-port=9223 </dev/null >/dev/null 2>&1 9>&- &
    echo $! >"$pid"
    for _ in {1..100}; do up && break; sleep 0.1; done
  fi
  exec 9>&-
  exec socat - TCP4:127.0.0.1:9223
fi

# Established connections to Chrome's port (9223 is 2407 in hex, 01 is ESTABLISHED)
busy() { grep -qE '^ *[0-9]+: [0-9A-F]+:2407 [0-9A-F]+:[0-9A-F]+ 01 ' /proc/net/tcp; }

rm -f "$pid" # left by a container that was killed
trap 'exit 0' TERM INT
socat TCP4-LISTEN:9222,fork,reuseaddr EXEC:"bash $0 connect" &
listener=$!
while kill -0 "$listener" 2>/dev/null; do
  sleep 5 &
  wait $!
  [[ -f $pid ]] || continue
  (
    flock 9
    if busy; then touch "$used"; exit; fi
    (($(date +%s) - $(stat -c %Y "$used") < idle)) && exit
    echo "Chrome stops"
    chrome=$(<"$pid")
    kill -TERM -- "-$chrome" 2>/dev/null
    for _ in {1..30}; do kill -0 "$chrome" 2>/dev/null || break; sleep 0.1; done
    kill -KILL -- "-$chrome" 2>/dev/null
    rm -f "$pid"
  ) 9>"$lock"
done
exit 1
