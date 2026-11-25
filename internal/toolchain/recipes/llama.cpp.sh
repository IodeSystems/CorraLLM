#!/usr/bin/env bash
# llama.cpp recipe — probe | upstream | preflight | install-deps | build
#
# P25a implements everything except `build`, which is P25c and refuses loudly
# rather than half-building.

DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=./common.sh
source "$DIR/common.sh"

BIN_NAME=${TOOL_BIN:-llama-server}

# ---------------------------------------------------------------------------
# probe
#
# llama-server WRITES ITS VERSION TO STDERR and exits 0:
#
#   version: 10380 (0b1bad14f)
#   built with Clang 18.1.3 for Linux x86_64
#
# `v=$(llama-server --version)` therefore captures the empty string and reports
# "version unknown" on a perfectly good binary. Merging the streams is the whole
# trick, and it is why this is a recipe rather than a generic `--version` call.
# ---------------------------------------------------------------------------
probe() {
    local bindir; bindir=$(tool_bin_dir)
    local path="$bindir/$BIN_NAME"

    if [ ! -x "$path" ]; then
        printf '{"present":false,"path":%s,"version":"","commit":"","source":"","stamp":"","error":""}\n' \
            "$(jstr "$path")"
        return 0
    fi

    local banner version commit source stamp
    banner=$("$path" --version 2>&1 | head -2)
    # "version: 10380 (0b1bad14f)" → version "10380 (0b1bad14f)", commit "0b1bad14f"
    version=$(printf '%s' "$banner" | sed -n 's/^version: *\(.*\)$/\1/p' | head -1)
    commit=$(printf '%s' "$version" | sed -n 's/.*(\([0-9a-f]\{6,\}\)).*/\1/p' | head -1)
    stamp=$(stamp_read "$bindir")

    if [ -n "$version" ]; then
        source=binary
    elif [ -n "$stamp" ]; then
        version=$(stamp_field "$stamp" head)
        commit=$version
        source=stamp
    fi

    printf '{"present":true,"path":%s,"version":%s,"commit":%s,"source":%s,"stamp":%s,"error":""}\n' \
        "$(jstr "$path")" "$(jstr "$version")" "$(jstr "$commit")" \
        "$(jstr "$source")" "$(jstr "$stamp")"
}

# upstream compares the installed commit against the pin's remote head. Uses the
# binary's own commit when there is no stamp, so an ADOPTED ml-kit build still
# reports drift.
#
# The stamp wins when both exist. For a build this recipe made they agree; they
# differ for a build made from a fork branch with the patches committed (box1
# 11-24: banner eed62b1e5, the fork's own commit; stamp = upstream base + patch
# hash), and there the banner would read as "not at the pin" forever and start
# a scheduled build every day.
upstream() {
    local bindir; bindir=$(tool_bin_dir)
    local path="$bindir/$BIN_NAME" localrev=""
    localrev=$(stamp_field "$(stamp_read "$bindir")" head)
    if [ -z "$localrev" ] && [ -x "$path" ]; then
        localrev=$("$path" --version 2>&1 | sed -n 's/.*(\([0-9a-f]\{6,\}\)).*/\1/p' | head -1)
    fi
    emit_upstream "$localrev"
}

# ---------------------------------------------------------------------------
# preflight
#
# Seconds, never compiles. CUDA is deliberately NOT a hard requirement: llama.cpp
# builds CPU-only and that is a legitimate configuration (the Mac has no nvcc and
# is not broken). It is reported as a note so the absence is visible without
# being fatal.
# ---------------------------------------------------------------------------
preflight() {
    local missing_names=() missing_pkgs=() notes=() cmds=()

    have git   || { missing_names+=("git");   missing_pkgs+=("git"); }
    have cmake || { missing_names+=("cmake"); missing_pkgs+=("cmake"); }
    if ! have c++ && ! have g++ && ! have clang++; then
        missing_names+=("a C++ compiler")
        missing_pkgs+=("build-essential")
    fi

    if have nvidia-smi; then
        local archs
        archs=$(nvidia-smi --query-gpu=compute_cap --format=csv,noheader,nounits 2>/dev/null \
            | awk -F. 'NF==2 { printf "%d%d\n", $1, $2 }' | sort -un | paste -sd';')
        if [ -n "$archs" ]; then
            notes+=("CUDA build: targets arch(s) $archs — every card present contributes, so one binary serves a mixed box")
        fi
        if ! have nvcc && ! ls -d /usr/local/cuda-[0-9]*/bin/nvcc >/dev/null 2>&1; then
            notes+=("nvidia-smi present but no nvcc found — the build would fall back to CPU-only")
        fi
    else
        notes+=("no NVIDIA GPU detected — builds CPU-only, which is supported")
    fi

    local ok=1
    [ ${#missing_names[@]} -eq 0 ] || ok=0
    if [ ${#missing_pkgs[@]} -gt 0 ]; then
        local c; c=$(pkg_install_cmd "${missing_pkgs[@]}")
        [ -n "$c" ] && cmds+=("$c")
    fi

    printf '{"ok":%s,"runnable":true,"missing":%s,"packages":%s,"commands":%s,"notes":%s}\n' \
        "$(jbool "$ok")" \
        "$(jarr ${missing_names[@]+"${missing_names[@]}"})" \
        "$(jarr ${missing_pkgs[@]+"${missing_pkgs[@]}"})" \
        "$(jarr ${cmds[@]+"${cmds[@]}"})" \
        "$(jarr ${notes[@]+"${notes[@]}"})"
}

# install-deps runs what preflight said was missing. The agent refuses to call
# this at all unless started with --allow-install-deps; reaching here means the
# operator asked for it on this host, twice.
install_deps() {
    local pf; pf=$(preflight)
    local pkgs
    pkgs=$(printf '%s' "$pf" | sed -n 's/.*"packages":\[\([^]]*\)\].*/\1/p' | tr -d '"' | tr ',' ' ')
    if [ -z "${pkgs// /}" ]; then
        printf '{"ok":true,"ran":[],"error":""}\n'
        return 0
    fi
    # shellcheck disable=SC2086
    local cmd; cmd=$(pkg_install_cmd $pkgs)
    if [ -z "$cmd" ]; then
        printf '{"ok":false,"ran":[],"error":%s}\n' \
            "$(jstr "no supported package manager; install by hand: $pkgs")"
        return 0
    fi
    say "running: $cmd"
    if eval "$cmd" >&2; then
        printf '{"ok":true,"ran":%s,"error":""}\n' "$(jarr "$cmd")"
    else
        printf '{"ok":false,"ran":%s,"error":%s}\n' "$(jarr "$cmd")" "$(jstr "install failed; see log")"
    fi
}

# fa_all_quants is the -DGGML_CUDA_FA_ALL_QUANTS value a build passes: ON
# unless GGML_CUDA_FA_ALL_QUANTS=OFF is in the environment. OFF compiles cmake's
# default flash-attention list (f16, bf16, q4_0-q4_0, q8_0-q8_0, f8_e4m3 pairs),
# which covers every box1 config (all q8_0/q8_0, 2026-11-15) at a fraction of the
# compile time; a config with a mixed K/V cache pair needs ON. Anything but
# ON/OFF is refused: a typo that silently built OFF would ship a binary missing
# the kernels its config asks for.
fa_all_quants() {
    case "${GGML_CUDA_FA_ALL_QUANTS:-ON}" in
        ON|on|1)   printf 'ON' ;;
        OFF|off|0) printf 'OFF' ;;
        *)         return 1 ;;
    esac
}

# ---------------------------------------------------------------------------
# build
#
# Align → patch → configure → compile → install → stamp. Refuses on an adopted
# entry: TOOL_INSTALLED_AT means somebody else owns that tree, and the first
# thing a build does is `git clean -xdf`.
# ---------------------------------------------------------------------------
build() {
    local started=$SECONDS
    local src; src=$(tool_src_dir)
    local bindir; bindir=$(tool_bin_dir)

    if adopted; then
        die "refusing to build an adopted install ($TOOL_INSTALLED_AT) — corrallm does not write to a tree it does not own; drop installedAt to manage it here"
    fi

    # Patches are reverted BEFORE aligning, or align_tree sees them as the
    # human's uncommitted work and refuses to move the tree.
    unapply_patches "$src"
    # The PIN wins over the tracked ref here, and only here: `upstream` still
    # asks where the branch has got to, so holding a build back does not cost
    # the ability to see what you are holding it back from.
    local want; want=$(effective_ref)
    pinned && say "=== pinned at $want (tracking $TOOL_REF)"
    align_tree "$src" "$want" "$TOOL_URL" || die "could not align $src to $want"
    apply_patches "$src" || die "patch set does not apply to $(current_head "$src")"

    local head archs stamp_now
    head=$(current_head "$src")
    archs=$(cuda_arch_spec)
    # The stamp carries HEAD *and* the patch hash *and* the arch list: `git
    # apply` does not move HEAD, and adding a GPU changes neither HEAD nor the
    # patches, so a HEAD-only stamp skips builds that are genuinely needed.
    stamp_now="head=$head patches=$(patch_set_hash) archs=$archs"
    # OFF changes which kernels exist, so it is in the stamp; ON (the default) is
    # left out so the stamps of existing builds still match.
    local faq; faq=$(fa_all_quants) || die "GGML_CUDA_FA_ALL_QUANTS=${GGML_CUDA_FA_ALL_QUANTS} — must be ON or OFF"
    [ "$faq" = "OFF" ] && stamp_now="$stamp_now fa_all_quants=OFF"

    if [ "${TOOL_FORCE:-0}" != "1" ] && [ -x "$bindir/$BIN_NAME" ] && [ "$(stamp_read "$bindir")" = "$stamp_now" ]; then
        say "up-to-date at $stamp_now; skipping build"
        printf '{"ok":true,"skipped":true,"id":%s,"head":%s,"stamp":%s,"seconds":%d,"error":""}\n' \
            "$(jstr "$(active_build)")" "$(jstr "$head")" "$(jstr "$stamp_now")" "$((SECONDS - started))"
        return 0
    fi

    say "=== building $src (archs=$archs)"
    (
    cd "$src" || exit 1
    git clean -xdf >&2

    # Pin ONE toolchain for both languages.
    #
    # ggml's cmake/common.cmake computes its warning flags from a single
    # compiler id and applies the C set to C targets — so a box whose `cc` and
    # `c++` disagree gets one compiler's flags handed to the other. box1 is
    # exactly that box: `cc` is gcc 13.3 and `c++` is clang 18.1.3, which fails
    # the build at 2% with
    #   cc: error: unrecognized command-line option '-Wunreachable-code-break'
    # on ggml.c, sha256.c and friends. ml-kit's builder exports CC/CXX=clang and
    # never sees this; dropping that was what broke the first run here.
    #
    # An explicit CC/CXX from the caller always wins.
    if [ -z "${CC:-}" ] && [ -z "${CXX:-}" ] && have clang && have clang++; then
        CC=$(command -v clang); CXX=$(command -v clang++)
        export CC CXX
        say "  toolchain: $CC / $CXX (pinned; this host's cc and c++ disagree)"
    elif [ -n "${CC:-}" ] || [ -n "${CXX:-}" ]; then
        say "  toolchain: CC=${CC:-<default>} CXX=${CXX:-<default>} (from the environment)"
    fi

    # $ORIGIN, not the absolute build tree, as the build RPATH: install_build
    # copies build/bin into builds/<id>, and the copy must load the libraries
    # beside it. With cmake's default the copy loaded them from src/build/bin,
    # which the next rebuild's `git clean -xdf` deletes — every spawn during a
    # rebuild then failed with exit 127 (box1, 2026-09-26).
    local args=(-DCMAKE_BUILD_TYPE=Release -DCMAKE_BUILD_RPATH_USE_ORIGIN=ON)
    if have nvidia-smi && [ "$archs" != "cpu" ]; then
        nvidia-smi --query-gpu=name,compute_cap --format=csv,noheader 2>/dev/null | sed 's/^/  /' >&2
        args+=(
            -DGGML_CUDA=ON
            -DGGML_CUDA_F16=ON
            -DGGML_CUDA_FORCE_MMQ=ON
            -DCMAKE_CUDA_ARCHITECTURES="$archs"
            # The full matrix of KV-cache quantisation combinations for flash
            # attention. Not architecture-specific, but the configs here run
            # `-fa on` with quantised K/V, so a card built without it would be
            # missing exactly the kernels it needs. GGML_CUDA_FA_ALL_QUANTS=OFF in
            # the environment trims it to cmake's default list (fa_all_quants).
            -DGGML_CUDA_FA_ALL_QUANTS="$faq"
        )
        local cuda_home; cuda_home=$(cuda_toolkit_home)
        if [ -n "$cuda_home" ]; then
            export CUDACXX="$cuda_home/bin/nvcc"
            export PATH="$cuda_home/bin:$PATH"
            export LD_LIBRARY_PATH="$cuda_home/lib64:${LD_LIBRARY_PATH:-}"
            say "  using $cuda_home/bin/nvcc ($("$cuda_home/bin/nvcc" --version | sed -n 's/.*release \([0-9.]*\).*/\1/p' | head -1))"
            # CUDAToolkit_ROOT: the LIBRARIES (cudart, cuBLAS) must come from the
            # same install as the compiler. Without it, FindCUDAToolkit searched
            # the system first, and after the box's 24.04 -> 26.04 upgrade put a
            # distro CUDA 12.4 in /usr/lib, every build linked cuBLAS 12.4 — which
            # predates Blackwell — under kernels nvcc 13.3 compiled for it.
            # Production prefill fell ~1,000 -> ~200 tok/s and decode 106 -> ~50
            # (2026-10-05). Same code, same driver; only the linked cuBLAS differed.
            args+=(
                -DCMAKE_CUDA_COMPILER="$cuda_home/bin/nvcc"
                -DCUDAToolkit_ROOT="$cuda_home"
                -DCMAKE_CUDA_FLAGS="-I$cuda_home/include/"
                -DCMAKE_CXX_FLAGS="-I$cuda_home/include/"
            )
        fi
    elif [ "$(uname -s)" = "Darwin" ]; then
        # Not CPU-only: llama.cpp's cmake defaults GGML_METAL=ON on Apple and
        # embeds the shader library, so this produces a Metal build without a
        # flag from us. Saying "CPU-only" here sent a reader looking for the
        # missing GPU flag that was never missing.
        say "  no CUDA; Apple platform — cmake enables Metal by default"
    else
        say "  no CUDA GPU detected; building CPU-only (supported)"
    fi

    cmake -B build "${args[@]}" >&2 || exit 1
    cmake --build build --config Release --parallel "$(cpu_count)" >&2 || exit 1
    ) || die "build failed; see log"
    check_cuda_runtime_matches "$src/build/bin" || die "build links the wrong CUDA runtime; not installed (production keeps its current build)"

    local id; id=$(build_id "$head")
    install_build "$src/build/bin" "$id"
    stamp_write "$(builds_dir)/$id" "$stamp_now"
    # The compilers, as cmake identified them for this configure.
    local cm; cm=$(ls -d "$src"/build/CMakeFiles/[0-9]* 2>/dev/null | tail -1)
    record_toolchain "$(builds_dir)/$id" nvcc "$(sed -n 's/^set(CMAKE_CUDA_COMPILER_VERSION "\(.*\)")/\1/p' "$cm/CMakeCUDACompiler.cmake" 2>/dev/null)"
    record_toolchain "$(builds_dir)/$id" cxx "$(sed -n 's/^CMAKE_CXX_COMPILER:[A-Z]*=//p' "$src/build/CMakeCache.txt" 2>/dev/null | head -1) $(sed -n 's/^set(CMAKE_CXX_COMPILER_VERSION "\(.*\)")/\1/p' "$cm/CMakeCXXCompiler.cmake" 2>/dev/null)"
    prune_builds

    local version=""
    [ -x "$bindir/$BIN_NAME" ] && version=$("$bindir/$BIN_NAME" --version 2>&1 | sed -n 's/^version: *\(.*\)$/\1/p' | head -1)

    printf '{"ok":true,"skipped":false,"id":%s,"head":%s,"version":%s,"stamp":%s,"seconds":%d,"error":""}\n' \
        "$(jstr "$id")" "$(jstr "$head")" "$(jstr "$version")" "$(jstr "$stamp_now")" "$((SECONDS - started))"
}

# check_cuda_runtime_matches refuses a CUDA build whose libggml-cuda links a CUDA
# runtime of a different MAJOR version than the nvcc that compiled it.
#
# A mismatch does not fail to load — the GPU kernels run, just through a
# cuBLAS that may not know the card — so it shows up only as a slow box, days
# later. 2026-10-05: an OS upgrade put CUDA 12.4 in /usr/lib, builds compiled by
# nvcc 13.3 linked libcublas.so.12, and production ran at a fifth of its prefill
# speed until someone noticed. Failing the build keeps the last good one active.
check_cuda_runtime_matches() {
    local bindir=$1 lib nvcc_major linked_major
    lib=$(ls "$bindir"/libggml-cuda.so 2>/dev/null | head -1)
    [ -n "$lib" ] || return 0 # not a CUDA build
    # The SAME toolkit the build used — cuda_toolkit_home, not whatever nvcc
    # is first on PATH: on this box that is the distro's 12.4, the very
    # install this guard exists to keep out.
    local nvcc="${CUDACXX:-}" home
    if [ -z "$nvcc" ]; then
        home=$(cuda_toolkit_home)
        nvcc="${home:+$home/bin/}nvcc"
    fi
    nvcc_major=$("$nvcc" --version 2>/dev/null | sed -n 's/.*release \([0-9]*\)\..*/\1/p' | head -1)
    linked_major=$(ldd "$lib" 2>/dev/null | sed -n 's/.*libcudart\.so\.\([0-9]*\) .*/\1/p' | head -1)
    if [ -z "$nvcc_major" ] || [ -z "$linked_major" ]; then
        say "  could not compare CUDA versions (nvcc ${nvcc_major:-?}, linked libcudart ${linked_major:-?}); continuing"
        return 0
    fi
    if [ "$nvcc_major" != "$linked_major" ]; then
        say "  CUDA MISMATCH: compiled by nvcc $nvcc_major but libggml-cuda links libcudart.so.$linked_major:"
        ldd "$lib" | grep -E "libcudart|libcublas" | sed 's/^/    /' >&2
        return 1
    fi
    say "  CUDA runtime matches the compiler (major $nvcc_major)"
}

case "${1:-}" in
    probe)        require_tool_root; probe ;;
    builds)       require_tool_root; builds_verb ;;
    activate)     require_tool_root; activate_verb ;;
    upstream)     require_tool_root; require_env TOOL_URL TOOL_REF; upstream ;;
    build)        require_tool_root; require_env TOOL_NAME TOOL_URL TOOL_REF; build ;;
    preflight)    preflight ;;
    install-deps) install_deps ;;
    *)            die "unknown verb: ${1:-<none>}" ;;
esac
