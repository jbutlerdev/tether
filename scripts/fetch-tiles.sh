#!/usr/bin/env bash
# fetch-tiles.sh — populate the console's offline tile cache.
#
# The web console serves map tiles from an on-disk z/x/y.png cache
# ([webui] tiles_dir) so the map works with no internet. This fetcher
# fills it in two bands:
#
#   world   z0..WORLD_MAX_Z   every tile (z6 world = ~4k tiles, ~40 MB)
#   region  z(WORLD_MAX_Z+1)..REGION_MAX_Z   only the fleet's bounding
#           box (default: greater New England), so zoom-out past the
#           local map stays inked without downloading a continent.
#
# Resumable (existing tiles are skipped), polite (sequential, ~6 rps,
# honest User-Agent per the OSM tile usage policy), and idempotent —
# safe to re-run weekly to refresh.
#
# Usage:  scripts/fetch-tiles.sh [--tiles DIR] [--lat-min A --lat-max B
#          --lon-min C --lon-max D] [--world-z N] [--region-z N]
set -euo pipefail

TILES="${HOME}/.local/share/tether/tiles"
LAT_MIN=41.2 LAT_MAX=43.2 LON_MIN=-72.7 LON_MAX=-70.3
WORLD_MAX_Z=6 REGION_MAX_Z=14
UA="tether-console/0.8 (lab gitops map cache; contact: jbutlerdev@gmail.com)"

while [[ $# -gt 0 ]]; do
  case "$1" in
    --tiles) TILES="$2"; shift 2 ;;
    --lat-min) LAT_MIN="$2"; shift 2 ;;
    --lat-max) LAT_MAX="$2"; shift 2 ;;
    --lon-min) LON_MIN="$2"; shift 2 ;;
    --lon-max) LON_MAX="$2"; shift 2 ;;
    --world-z) WORLD_MAX_Z="$2"; shift 2 ;;
    --region-z) REGION_MAX_Z="$2"; shift 2 ;;
    *) echo "unknown arg: $1" >&2; exit 2 ;;
  esac
done

command -v curl >/dev/null || { echo "curl required" >&2; exit 1; }
mkdir -p "$TILES"

# tile ranges for a lat/lon box at zoom z (Web Mercator).
ranges() { # z -> "x0 x1 y0 y1"
  awk -v z="$1" -v la1="$LAT_MIN" -v la2="$LAT_MAX" -v lo1="$LON_MIN" -v lo2="$LON_MAX" 'BEGIN{
    n = lshift(1, z)
    x1 = int((lo1+180)/360*n); x2 = int((lo2+180)/360*n)
    PI = 3.14159265358979
    y1f = (1 - log(tan(la1*PI/180)+1/cos(la1*PI/180))/PI)/2*n
    y2f = (1 - log(tan(la2*PI/180)+1/cos(la2*PI/180))/PI)/2*n
    y1 = int(y1f); y2 = int(y2f)
    if (y1<0) y1=0; if (y2<0) y2=0; if (y1>=n) y1=n-1; if (y2>=n) y2=n-1
    if (x1<0) x1=0; if (x2<0) x2=0; if (x1>=n) x1=n-1; if (x2>=n) x2=n-1
    if (x1>x2) {t=x1;x1=x2;x2=t}
    if (y1>y2) {t=y1;y1=y2;y2=t}
    printf "%d %d %d %d", x1, x2, y1, y2
  }'
}

fetch() { # z x y
  local z="$1" x="$2" y="$3" out
  out="$TILES/$z/$x/$y.png"
  [[ -s "$out" ]] && return 0
  mkdir -p "$TILES/$z/$x"
  # single tile; tmp+mv so an interrupted download never looks cached.
  if curl -fsS --max-time 20 -A "$UA" -o "$out.part" \
      "https://tile.openstreetmap.org/$z/$x/$y.png" 2>/dev/null; then
    mv "$out.part" "$out"
    DONE=$((DONE+1))
  else
    rm -f "$out.part"
    FAIL=$((FAIL+1))
  fi
  [[ $(( (DONE+FAIL) % 200 == 0 )) -eq 0 ]] && \
    echo "$(date +%H:%M:%S) fetched=$((DONE+FAIL)) ok=$DONE fail=$FAIL (latest z$z/$x/$y)"
  sleep 0.15
}

DONE=0 FAIL=0 SKIPPED=0
echo "tiles: $TILES (world z0..$WORLD_MAX_Z + region z$((WORLD_MAX_Z+1))..$REGION_MAX_Z box ${LAT_MIN}..${LAT_MAX}, ${LON_MIN}..${LON_MAX})"

for z in $(seq 0 "$WORLD_MAX_Z"); do
  n=$((1 << z))
  for x in $(seq 0 $((n-1))); do
    for y in $(seq 0 $((n-1))); do
      fetch "$z" "$x" "$y"
    done
  done
  echo "world z$z done ($(date +%H:%M:%S))"
done

for z in $(seq $((WORLD_MAX_Z+1)) "$REGION_MAX_Z"); do
  read -r x1 x2 y1 y2 <<<"$(ranges "$z")"
  echo "region z$z: x $x1..$x2 y $y1..$y2 ($(( (x2-x1+1)*(y2-y1+1) )) tiles)"
  for x in $(seq "$x1" "$x2"); do
    for y in $(seq "$y1" "$y2"); do
      fetch "$z" "$x" "$y"
    done
  done
  echo "region z$z done ($(date +%H:%M:%S))"
done

echo "complete: $DONE fetched, $FAIL failed, $(du -sh "$TILES" | cut -f1) cached"
