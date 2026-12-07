# Pinned by digest (Scorecard Pinned-Dependencies). The tag is kept for
# readability; Docker resolves by the digest. Update both together -- use the
# multi-arch manifest-list (index) digest, NOT a local arch-specific one, so
# the pin resolves on any build arch:
#   docker buildx imagetools inspect python:3.14-slim --format '{{.Manifest.Digest}}'
#
# 3.14, the latest mainline CPython every native package in this closure
# ships a linux/amd64 + linux/arm64 wheel for (#1068; torch now 2.15.0,
# torchaudio 2.11.1, ctranslate2 4.9.1, onnxruntime 1.32.0, av, numpy,
# tokenizers, ... all publish cp314 manylinux wheels on both arches; the
# lock's --only-binary recipe enforces that, with demucs and
# antlr4-python3-runtime the two pure-Python sdist-only exceptions). 3.13 was the
# ceiling while torch was held at 2.8.0, which has no cp314 wheel (#1017).
# 3.11-slim, 3.13-slim and 3.14-slim all resolve to Debian trixie (glibc
# 2.41), so the amd64 execstack analysis below is unaffected by the bump.
FROM python:3.14-slim@sha256:51dafde81dbdb6ebde285137a295cf18a47ca95234fe388a343719cb97305b3d

# ffmpeg decodes every upload (app.decode_pcm is the sidecar's ONE audio
# decode path, #1016), so any container Canticle's library holds is accepted;
# libsndfile backs the soundfile dependency pulled in by the ML stack.
# patchelf clears the executable-stack flag on ctranslate2's bundled library
# (see below).
RUN apt-get update && apt-get install -y --no-install-recommends \
        libsndfile1 \
        ffmpeg \
        patchelf \
    && rm -rf /var/lib/apt/lists/*

# Image provenance (mirrors deploy/yamnet-detector's LABEL block). Model
# choices (Demucs for separation, faster-whisper + a direct wav2vec2 load for
# forced alignment, #1016) are informed by rzru/nightingale (GPL-3.0-or-later
# per its own repository, confirmed at authoring time) as a reference
# implementation -- this sidecar is an independent, from-scratch FastAPI
# service and vendors none of Nightingale's code, only the choice of
# libraries. See README.md "Licensing and provenance".
LABEL org.opencontainers.image.source="https://github.com/sydlexius/canticle" \
      org.opencontainers.image.description="Forced-alignment sidecar (Demucs + faster-whisper + wav2vec2) for canticle word-sync generation" \
      org.opencontainers.image.licenses="GPL-3.0" \
      net.sydlexius.canticle.aligner.reference="rzru/nightingale (GPL-3.0-or-later)"

WORKDIR /app

# One full transitive lock PER ARCHITECTURE (#1017), not requirements.txt's
# former top-level-only pins: torch/torchaudio resolve to arch-specific
# `+cpu` wheels from the PyTorch CPU index
# (https://download.pytorch.org/whl/cpu), so amd64 and arm64 need separate
# hash sets even where the package/version string agrees. Both files are
# COPYed in (the image is tiny either way) and TARGETARCH -- set
# automatically by buildx, not hand-passed -- selects which one this build
# actually installs.
ARG TARGETARCH
# VARIANT selects the torch build (#1013): `cpu` (default, amd64 + arm64) or
# `cuda` (amd64 only, torch +cu132 on CUDA 13.2 with pip-provided nvidia-*
# libraries, plus CUDA 12 cuBLAS for ctranslate2; no CUDA base image is
# needed, the host's NVIDIA container toolkit injects libcuda). Everything
# else in the file is shared by both variants.
ARG VARIANT=cpu
COPY requirements-linux-amd64.txt requirements-linux-amd64-cuda.txt requirements-linux-arm64.txt ./

# --require-hashes (Scorecard Pinned-Dependencies), matching
# deploy/yamnet-detector's Dockerfile. --extra-index-url, not --index-url:
# the CPU index mirrors more than torch/torchaudio (numpy, jinja2,
# markupsafe, filelock, fsspec, networkx, pillow, sympy, typing-extensions,
# and others also resolve from it), so it must ADD to PyPI rather than
# replace it -- --index-url would drop everything else in the lock that only
# PyPI carries. This is still CUDA-safe regardless of which index actually
# serves a given package: --require-hashes checks EVERY pin in the lock
# (not just torch/torchaudio) against the exact sha256 recorded when the
# lock was generated against the CPU index resolution, so a same-name,
# same-version artifact from the wrong index (or a future PyPI release)
# fails the hash check rather than installing silently. torch/torchaudio
# specifically pin `torch==2.15.0+cpu` / `torchaudio==2.11.1+cpu` on both
# arches -- an exact version string pip cannot satisfy from PyPI's `2.15.0`
# CUDA build, so it is forced to the CPU index regardless of search order.
# (torchaudio 2.11.1 declares only `torch>=2.11`; its extension is built
# against torch's stable ABI, see requirements.in.)
# The CUDA variant (VARIANT=cuda, #1013) installs its own lock from cu132
# (`torch==2.15.0+cu132`, same exact-local-version argument as `+cpu`).
# Quoted with a `:-` default (not bare "$TARGETARCH"): this script runs
# under `set -u`, and an unset TARGETARCH -- buildx always sets it, but a
# plain `docker build` without buildx, or `docker build .` on an older
# Docker default builder, may not -- would otherwise make the shell itself
# fail on the unbound-variable reference ("parameter not set") before the
# case statement's own `*)` branch ever runs, losing the descriptive FATAL
# line below. Verified: a bare `$TARGETARCH` under `set -u` with
# DOCKER_BUILDKIT=0 dies with the shell's own "parameter not set" (exit 2);
# `${TARGETARCH:-}` reaches `*)` and prints the FATAL message (exit 1).
RUN set -eu; \
    case "${VARIANT}-${TARGETARCH:-}" in \
        cpu-amd64) lock=requirements-linux-amd64.txt; index=cpu ;; \
        cpu-arm64) lock=requirements-linux-arm64.txt; index=cpu ;; \
        cuda-amd64) lock=requirements-linux-amd64-cuda.txt; index=cu132 ;; \
        *) echo "FATAL: no hash lock for VARIANT=${VARIANT} TARGETARCH=${TARGETARCH:-<unset>} (cpu: amd64/arm64, cuda: amd64)" >&2; exit 1 ;; \
    esac; \
    pip install --no-cache-dir --require-hashes \
        --extra-index-url "https://download.pytorch.org/whl/$index" \
        -r "$lock"

# HISTORICAL (#1016 dropped whisperx): whisperx 3.4.3 pinned
# ctranslate2<4.5.0, which resolved 4.4.0, whose x86_64 wheel bundled
# libctranslate2-*.so with a PT_GNU_STACK header requesting an executable
# stack (RWE); this base image's glibc (2.41, Debian trixie) refused to
# dlopen such a library, so `import ctranslate2` -- and with it every
# /align -- failed with "cannot enable executable stack". The library does
# not actually need an executable stack, so this clears the flag on exactly
# that file rather than relaxing the loader for the whole process
# (GLIBC_TUNABLES=glibc.rtld.execstack=2 also works, but re-enables the
# exec-stack allowance for every library the process loads). Without
# whisperx's pin, faster-whisper now resolves ctranslate2 4.9.1, already
# clear on both arches (README.md "amd64: ctranslate2's executable-stack
# flag" has the measured before/after) -- this step is KEPT as a guard
# against a future downgrade reintroducing the flag. The glob fails the
# build if it matches nothing, so a ctranslate2 upgrade that renames or
# moves the library is caught here rather than shipping unpatched. On
# aarch64 the flag is already clear and --clear-execstack is a no-op; the
# verify loop asserts the final state on both arches.
RUN set -eu; \
    site="$(python -c 'import sysconfig; print(sysconfig.get_paths()["purelib"])')"; \
    set -- "$site"/ctranslate2.libs/libctranslate2-*.so*; \
    if [ ! -e "$1" ]; then \
        echo "FATAL: no libctranslate2 under $site/ctranslate2.libs" >&2; exit 1; \
    fi; \
    for lib in "$@"; do \
        echo "before: $lib $(patchelf --print-execstack "$lib")"; \
        patchelf --clear-execstack "$lib"; \
        state="$(patchelf --print-execstack "$lib")"; \
        echo "after:  $lib $state"; \
        [ "$state" = "execstack: -" ] || { echo "FATAL: execstack still set on $lib" >&2; exit 1; }; \
    done

# CUDA variant only: ctranslate2 dlopens libcublas.so.12 by SONAME, and (unlike
# torch, whose own DT_RPATH finds its libraries) nothing points the loader at
# the pip-installed cuBLAS. Register its directory with ldconfig rather than
# setting LD_LIBRARY_PATH, so the fix also holds for `docker exec`/child
# processes. ctranslate2 4.9.1 needs no cuDNN at all (its CUDA runtime is
# static, so the cuDNN 8 workaround the 4.4.0 build needed is gone).
# Two cuBLAS majors coexist here on purpose: torch 2.15.0+cu132 links CUDA 13
# cuBLAS (libcublas.so.13, from nvidia-cublas, in nvidia/cu13/lib), while
# ctranslate2 4.9.1 is a CUDA 12 build and needs libcublas.so.12, which only
# nvidia-cublas-cu12 (requirements-cuda.in) provides, in nvidia/cublas/lib.
# Only that CUDA 12 directory is registered: the sonames differ, so nothing
# torch loads can resolve to it, and torch's own libraries carry a DT_RPATH
# ($ORIGIN/../../nvidia/cu13/lib, ...) that the loader searches before the
# ld.so cache anyway. The directory test fails the build if the wheel is
# missing or moved rather than writing a dead ldconfig entry.
# libquadmath0: torch 2.15.0 bundles torch/lib/libgfortran.so.5 (2.14.1+cu126
# did not), which NEEDs libquadmath.so.0, absent from the slim base. No torch
# library links it today, but smoke_cuda.py loads every bundled library, so
# ship the dependency rather than skip the file. CUDA-only because Debian
# builds the package only for x86 (and the CUDA variant is amd64-only).
RUN if [ "$VARIANT" = cuda ]; then \
        set -eu; \
        apt-get update; \
        apt-get install -y --no-install-recommends libquadmath0; \
        rm -rf /var/lib/apt/lists/*; \
        site="$(python -c 'import sysconfig; print(sysconfig.get_paths()["purelib"])')"; \
        [ -e "$site/nvidia/cublas/lib/libcublas.so.12" ] || { echo "FATAL: no CUDA 12 cuBLAS at $site/nvidia/cublas/lib (nvidia-cublas-cu12 missing from the CUDA lock?)" >&2; exit 1; }; \
        echo "$site/nvidia/cublas/lib" > /etc/ld.so.conf.d/nvidia-cublas-cu12.conf; \
        ldconfig; \
    fi

COPY app.py _aligner_models.py smoke_decode.py smoke_cuda.py .

# Build-time smoke check: fail the BUILD if the ML stack cannot load, since
# /health is liveness only and models load lazily, so a broken native import
# would otherwise surface only as a 500 on the first /align in production
# (exactly how the ctranslate2 exec-stack failure shipped). Imports every
# module the real /align path uses (#1016: faster-whisper for the transcript,
# torchaudio + transformers for the two forced-alignment model kinds). Also
# asserts the image stayed CPU-only (a CUDA torch build or any nvidia-* /
# triton distribution means the CPU index was bypassed) and that every
# app.ALIGN_MODELS entry resolves to a real torchaudio.pipelines bundle or
# looks like a Hugging Face repo id -- catching a typo/rename in the language
# table here rather than at request time. Model WEIGHTS are not downloaded
# here (no network, no baked weights -- see README "Known limitations"), only
# the torchaudio.pipelines bundle NAME is checked to exist.
# forced_align/merge_tokens are CALLED, not just imported (#1068): torchaudio
# 2.11 is a stable-ABI extension paired with a newer torch, and an import
# succeeds even when the compiled op is missing or will not bind (the
# decorator only fails at call time). The 4-frame, 2-token emission below has
# one best Viterbi path by a wide margin (1,1,blank,2), so the asserted spans
# are exact, not a tolerance.
RUN python -c "\
import torch; \
from torchaudio.functional import forced_align, merge_tokens; \
em = torch.log(torch.tensor([[[0.1, 0.8, 0.1], [0.1, 0.8, 0.1], [0.8, 0.1, 0.1], [0.1, 0.1, 0.8]]])); \
path, scores = forced_align(em, torch.tensor([[1, 2]], dtype=torch.int32), blank=0); \
spans = [(s.token, s.start, s.end) for s in merge_tokens(path[0], scores[0].exp(), blank=0)]; \
assert spans == [(1, 0, 2), (2, 3, 4)], 'forced_align/merge_tokens returned %r' % spans; \
print('forced_align ok:', spans)"
RUN python -c "\
import os, ctranslate2, faster_whisper, torchaudio, torch, transformers; \
import demucs.pretrained, demucs.apply; \
from torchaudio.functional import forced_align, merge_tokens; \
from transformers import Wav2Vec2ForCTC, Wav2Vec2Processor; \
from importlib.metadata import distributions; \
gpu = sorted(d.metadata['Name'] for d in distributions() \
    if d.metadata['Name'].lower().startswith(('nvidia-', 'triton'))); \
cpu = os.environ['VARIANT'] == 'cpu'; \
assert not cpu or torch.version.cuda is None, 'CUDA torch build installed: %s' % torch.__version__; \
assert not cpu or not gpu, 'GPU distributions installed: %s' % gpu; \
import app, _aligner_models; \
torch_langs = [lang for lang, name in app.ALIGN_MODELS.items() \
    if app.is_torchaudio_align_model(name, torchaudio)]; \
assert torch_langs, 'no ALIGN_MODELS entry resolves to a torchaudio.pipelines bundle'; \
bad = [(lang, name) for lang, name in app.ALIGN_MODELS.items() \
    if not app.is_torchaudio_align_model(name, torchaudio) and '/' not in name]; \
assert not bad, 'ALIGN_MODELS entries neither a torchaudio bundle nor a HF repo id: %r' % bad; \
print('smoke ok: torch', torch.__version__, 'ctranslate2', ctranslate2.__version__, \
    'faster_whisper', faster_whisper.__version__, 'torch-type langs', sorted(torch_langs))"

# CUDA variant only: the inverted check (#1013). No GPU exists at build time,
# so this proves the LIBRARIES resolve, which is what otherwise fails as a
# runtime segfault on the first /align. See smoke_cuda.py.
RUN if [ "$VARIANT" = cuda ]; then python smoke_cuda.py; fi

# Build-time decode smoke check against THIS image's ffmpeg (the CI test job
# uses the runner's apt ffmpeg, a different build): a synthetic concat
# playlist with a data: URL entry, forced through decode_pcm's exact argv,
# must decode 0 bytes, and a plain WAV must decode. See smoke_decode.py.
RUN python smoke_decode.py

# Model weights are NOT baked into this image at build time, unlike YAMNet's
# checksum-pinned SavedModel bake. Demucs, faster-whisper, and the forced-
# alignment models (torchaudio.pipelines / Hugging Face wav2vec2) each pull
# their own pretrained weights from their normal hubs (torch.hub / Hugging
# Face) on first use and cache them under HF_HOME / TORCH_HOME, both set
# below to paths under /data. Mount a persistent volume at /data in
# production so a container restart does not re-download weights. This is a deliberate
# deviation from yamnet's build-time bake (documented in README.md) -- there
# is no single canonical checksum to pin for an align-model set that varies
# per requested language.
ENV HF_HOME=/data/hf-cache \
    TORCH_HOME=/data/torch-cache

# transformers >= 5.25 kernelizes every model in from_pretrained() unless this
# is false: layers with a registered Hub kernel get their forward() swapped for
# compiled code fetched from kernels-community/* on the Hub at load time. That
# code sits outside the hash-pinned locks and --require-hashes, so turn it off.
# No behavior change today: wav2vec2's kernel-capable layers are its
# activations (GeLU by default, per each Hub model's config), whose Hub kernels
# are all cuda/rocm/xpu-only, and _aligner_models.py loads on CPU before
# .to(device). Delete this line to opt in to Hub kernels deliberately.
ENV USE_HUB_KERNELS=NO

# Drop privileges (matches the unprivileged posture of the rest of the stack).
RUN useradd -u 1000 -m appuser \
    && mkdir -p /data/hf-cache /data/torch-cache \
    && chown -R appuser:appuser /app /data
USER appuser

EXPOSE 8080

# Single worker: this sidecar is already heavy per-request (separation +
# transcription + alignment); a second worker would double the resident
# model-weight footprint (and, with a GPU, contend for the same device) for
# no throughput gain on a workload that is deliberately budgeted/serialized
# by the canticle caller, not fanned out (see epic #482's "budgeted candidate
# sweep" design -- one track in flight at a time is the intended shape).
CMD ["uvicorn", "app:app", "--host", "0.0.0.0", "--port", "8080", "--workers", "1"]
