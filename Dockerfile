# syntax=docker/dockerfile:1

FROM golang:1.27.5-alpine@sha256:8a75a689dd0c842764e6df05ff6d8a06fd2c2824f3668352f747bef28e6b39fa AS build

WORKDIR /src

# bash + curl run scripts/install-tailwind.sh (download + sha256 verify the
# node-free Tailwind standalone CLI); golang:alpine ships neither. libgcc +
# libstdc++ are the C++/unwind runtime the -musl Tailwind binary is dynamically
# linked against (_Unwind_* from libgcc_s, _ZSt*/__cxxabiv* from libstdc++);
# without them it aborts with "Error relocating ... symbol not found" (issue #366).
RUN apk add --no-cache bash curl libgcc libstdc++

COPY go.mod go.sum ./
RUN go mod download

COPY . .

# Generate the web UI assets in-image. They are no longer committed (issue #364):
# web/static/embed.go embeds web/static/css/output.css at COMPILE TIME, so templ
# + Tailwind MUST run before `go build`. Alpine is musl-linked, so install the
# -musl Tailwind variant (the glibc linux-x64 binary used in CI will not run
# here). SHA-validated by install-tailwind.sh against the release checksums.
RUN set -eux; \
    case "$(uname -m)" in \
      x86_64)  asset=tailwindcss-linux-x64-musl ;; \
      aarch64) asset=tailwindcss-linux-arm64-musl ;; \
      *) echo "unsupported build arch: $(uname -m)" >&2; exit 1 ;; \
    esac; \
    TAILWIND_ASSET="$asset" scripts/install-tailwind.sh /usr/local/bin/tailwindcss; \
    go tool templ generate; \
    /usr/local/bin/tailwindcss -i web/static/css/input.css -o web/static/css/output.css --minify

RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/canticle ./cmd/mxlrcgo-svc

FROM alpine:3.25.1@sha256:deacde40308b959536d03736c06b3d40e090189155a25fe244ec5c606cf9dc2e

# Runtime stage. KEEP IN SYNC with build/docker/Dockerfile.goreleaser (the goreleaser
# release image): identical base digest, apk packages, user, ENV, EXPOSE, VOLUME, entrypoint.
# The two differ only in how the binary arrives (built here vs copied by goreleaser).
LABEL org.opencontainers.image.source="https://github.com/sydlexius/canticle" \
      org.opencontainers.image.description="Fetch synced lyrics from Musixmatch and save .lrc files" \
      org.opencontainers.image.licenses="GPL-3.0" \
      net.unraid.docker.webui="http://[IP]:[PORT:50705]/"

# ffmpeg floor pinned to remediate CVE-2026-8461 (HIGH, fixed in Alpine 8.1.2-r0).
# The explicit version also cache-busts the GHA BuildKit layer so the image scan
# stops reusing a stale 8.1.1-r0 layer. Keep in sync with Dockerfile.goreleaser;
# raise/drop the floor when the base apk index ships a newer ffmpeg by default.
# mbedtls3 floor pinned to remediate the 3.6.6-r0 CVE batch (16 low-severity
# Alpine CVEs, fixed in 3.6.7-r0); raise/drop when the base index ships it by
# default.
# libssh floor pinned to remediate CVE-2026-59843 (MEDIUM, fixed in 0.12.2-r0):
# a zero max-packet-size in SSH_MSG_CHANNEL_OPEN spins later channel writes. It
# arrives TRANSITIVELY via ffmpeg, so it needs naming explicitly -- `apk upgrade`
# alone left 0.12.1-r0 in place because the pinned base digest predates the fix.
# Raise/drop when the base index ships it by default.
# openssl floor pinned to remediate the 3.5.7-r0 batch: 7 HIGH (CVSS 7.5) plus a
# MEDIUM and two LOW, all fixed in 3.5.8-r0 per the Alpine 3.24 secdb. It supplies
# libcrypto3/libssl3, which is what the scanner names. Pinned on `openssl` (the
# ORIGIN package apk resolves the floor against) rather than on either subpackage.
# Raise/drop when the base index ships it by default.
# expat floor raised to 2.11.0-r0 for the 2.10.0-r0 batch: 3 MEDIUM
# (CVE-2026-124317, CVE-2026-128241, CVE-2026-134703), all fixed in 2.11.0-r0 per
# the Alpine 3.24 index (earlier floors covered CVE-2026-113351, CVE-2026-115506,
# CVE-2026-117610, CVE-2026-118370, CVE-2026-77214, CVE-2026-102633,
# CVE-2026-66046, CVE-2026-76641, CVE-2026-76956, CVE-2026-76957). It supplies
# libexpat, which is what the scanner names; pinned on `expat` (the ORIGIN
# package apk resolves the floor against), same as openssl above. Arrives
# TRANSITIVELY, so `apk upgrade` alone leaves an older build in place while the
# base digest predates the fix, and a cached apk layer keeps it even after the
# index ships 2.11.0-r0.
# Raise/drop when the base index ships it by default.
# util-linux floor pinned to remediate the 2.42.1-r0 batch: 4 HIGH
# (CVE-2026-76642, CVE-2026-78408, CVE-2026-78409, CVE-2026-78410), a MEDIUM
# (CVE-2026-27456) and 3 LOW (CVE-2026-53612, CVE-2026-53613, CVE-2026-53614),
# all eight fixed in 2.42.3-r0 per the Alpine 3.24 secdb. It supplies
# libblkid/libmount, which is what the scanner names; pinned on `util-linux`
# (the ORIGIN package apk resolves the floor against), same as openssl/expat
# above. Arrives TRANSITIVELY, so `apk upgrade` alone leaves 2.42.1-r0 in place
# while the base digest predates the fix.
# Raise/drop when the base index ships it by default.
# libpng floor pinned to remediate CVE-2026-46675 (LOW, code-scanning alert 137),
# present in 1.6.58-r1 and fixed in 1.6.59-r0, which the Alpine 3.24 index now ships.
# Arrives TRANSITIVELY via ffmpeg, so `apk upgrade` alone leaves 1.6.58-r1 in
# place while the base digest predates the fix. Raise/drop when the base index
# ships it by default.
# zlib floor pinned to 1.4-r0, which the Alpine 3.24 index credits with
# CVE-2026-4738 (CRITICAL) on top of CVE-2026-85091 (HIGH, fixed in 1.3.2-r1).
# CVE-2026-4738 is in zlib's optional contrib/infback9 (Deflate64) decoder,
# which Alpine's libz does not compile in, but the scanner matches on package
# version, so the floor is what clears it. Arrives TRANSITIVELY, so `apk upgrade`
# alone leaves an older build in place while the base digest predates the fix,
# and a cached apk layer keeps it even after the index ships 1.4-r0.
# Raise/drop when the base index ships it by default.
# musl floor pinned to remediate CVE-2026-107891 (LOW, code-scanning alerts 144
# and 145), present in 1.2.6-r2 and fixed in 1.2.6-r3 per the Alpine 3.24 index.
# It supplies musl-utils, which the scanner also names; pinned on `musl` (the
# ORIGIN package). musl ships in the base image, so `apk upgrade` should take it,
# but a cached apk layer kept 1.2.6-r2; the explicit floor cache-busts it.
# Raise/drop when the base digest ships it by default.
# openssl floor raised to 3.5.9-r1 for the 3.5.9-r0 batch: 4 HIGH (CVE-2026-107496,
# CVE-2026-88823, CVE-2026-95691, CVE-2026-95692), fixed in 3.5.9-r1 per the
# Alpine 3.24 index. Supersedes the 3.5.8-r0 floor described above.
# libxml2 floor raised to 2.13.9-r5 for the 2.13.9-r3 batch: 6 HIGH (CVE-2026-11979,
# CVE-2026-86138, CVE-2026-86139, CVE-2026-86140, CVE-2026-86142, CVE-2026-86143)
# plus 6 MEDIUM/LOW (CVE-2026-0989, CVE-2026-0990, CVE-2026-0992, CVE-2026-1757,
# CVE-2026-86137, CVE-2026-86141), all fixed by 2.13.9-r5 per the Alpine 3.24 index
# (the earlier 2.13.9-r3 floor covered CVE-2026-86144). Arrives TRANSITIVELY via
# ffmpeg, so `apk upgrade` alone leaves an older build in place while the base
# digest predates the fix, and a cached apk layer keeps it even after the index
# ships 2.13.9-r5. Raise/drop when the base index ships it by default.
# ffmpeg floor raised to 8.1.4-r0, openssl to 3.5.10-r0 and busybox pinned at
# 1.37.0-r32 for the 2026-12 batch: 30 HIGH in ffmpeg 8.1.3-r0, 5 HIGH in openssl
# 3.5.9-r1 (libcrypto3/libssl3) and 1 HIGH in busybox 1.37.0-r31 (busybox,
# busybox-binsh, ssl_client), all clear at these versions per the Alpine 3.24
# index (a fresh build with the current grype DB scans clean). The floors exist to
# cache-bust the GHA BuildKit apk layer, which otherwise kept 8.1.3-r0/3.5.9-r1/
# 1.37.0-r31. busybox ships in the base image; pinned on `busybox` (the ORIGIN
# package). Supersede the earlier ffmpeg/openssl floors described above.
# Raise/drop when the base digest ships them by default.
# dbus-libs floor pinned to remediate CVE-2026-143951 (HIGH, CVSS 8.8) and
# CVE-2026-143952 (MEDIUM), present in 1.16.4-r1 and cleared by 1.16.6-r0, which
# the Alpine 3.25 index now ships. Arrives TRANSITIVELY (ffmpeg -> ffmpeg-libavdevice
# -> libpulse -> dbus-libs). A fresh build already resolves 1.16.6-r0; the floor
# cache-busts the GHA BuildKit apk layer that kept 1.16.4-r1. Pinned on `dbus-libs`,
# NOT the origin package `dbus`, which would add the dbus daemon to the image.
# Raise/drop when the base index ships it by default.
# busybox floor raised to 1.38.0-r13 for the 1.38.0-r9 batch (CVE-2026-38753,
# CVE-2026-38755, CVE-2026-124747, CVE-2025-60876), all fixed by r13 per the Alpine
# 3.25 security database. Supersedes the 1.37.0-r32 floor described above.
RUN apk add --no-cache bash ca-certificates "ffmpeg>=8.1.4-r0" "mbedtls3>=3.6.7-r0" "libssh>=0.12.2-r0" "openssl>=3.5.10-r0" "libxml2>=2.13.9-r5" "expat>=2.11.0-r0" "util-linux>=2.42.3-r0" "libpng>=1.6.59-r0" "zlib>=1.4-r0" "musl>=1.2.6-r3" "busybox>=1.38.0-r13" "dbus-libs>=1.16.6-r0" su-exec tzdata && \
    apk upgrade --no-cache && \
    { grep -q "^mxlrcgo:" /etc/group || addgroup mxlrcgo; } && \
    { id -u mxlrcgo >/dev/null 2>&1 || adduser -u 99 -G mxlrcgo -s /bin/bash -D mxlrcgo; } && \
    mkdir -p /config /music && \
    chown mxlrcgo:mxlrcgo /config /music

COPY --from=build /out/canticle /usr/local/bin/canticle
COPY build/docker/entrypoint.sh /entrypoint.sh
# Make the entrypoint executable and pre-ship bash completion: generate the
# static wrapper and source it from the system bashrc so interactive
# `docker exec -it ... bash` sessions get tab-completion with no manual sourcing.
# Alpine's bash compiles SYS_BASHRC=/etc/bash/bashrc (verified: that file is the
# one an interactive non-login shell reads here). We also write the conventional
# /etc/bash.bashrc for robustness if the base image ever changes; both are guarded.
RUN chmod +x /entrypoint.sh && \
    canticle completion bash > /etc/bash/canticle.bash && \
    printf '\n[ -f /etc/bash/canticle.bash ] && . /etc/bash/canticle.bash\n' \
      | tee -a /etc/bash/bashrc /etc/bash.bashrc > /dev/null

ENV MXLRC_DOCKER=true \
    MXLRC_SERVER_ADDR=0.0.0.0:50705

WORKDIR /config
EXPOSE 50705
VOLUME ["/config", "/music"]

# USER is intentionally omitted so entrypoint.sh can perform PUID/PGID
# remapping and volume ownership fixes as root before dropping to mxlrcgo.
ENTRYPOINT ["/entrypoint.sh"]
CMD ["canticle", "serve"]
