#!/usr/bin/env bash
# basalt recipe — probe | upstream | preflight | install-deps | build
#
# https://github.com/jesdga95/basalt — a C++/CUDA engine for a closed set of
# models (Qwen4-35B-A3B and friends, shipped as .basalt packs) behind a Python
# OpenAI/Anthropic-compatible server. Three things make it unlike the other
# recipes, and each shapes this one:
#
#  1. THE INSTALL IS A TREE, NOT A DIRECTORY OF BINARIES. `basalt serve` finds
#     "the directory above this binary" (install_root), chdirs there and runs
#     `<root>/.venv/bin/python -m serve.server`; serve/ imports tokenizer and
#     model_file from tools/. So a build is bin/ + serve/ + tools/ + data/ +
#     assets/ + a .venv, and `${tool:basalt}/bin/basalt` is the entry point —
#     BIN defaults to "bin/basalt", relative to the install directory.
#  2. THE VENV IS PART OF THE BUILD. It is created RELOCATABLE in the staging
#     tree and travels with the copy, so activating a build never leaves a
#     window where bin/ exists and its Python dependencies do not. Without
#     .venv the launcher falls back to the system python3, which has none of
#     numpy/jinja2/regex and dies at import.
#  3. A BUILD CONTAINS A CHOSEN SET OF MODELS (cmake BASALT_MODELS, required by
#     upstream). Default "qwen4exp;museglimmer", the ones served here; BASALT_MODELS in
#     the environment overrides, and it is in the stamp because it changes
#     what the binary can load.
#
# --version prints only the release ("v0.6.2"), never a commit, so the commit
# comes from the stamp, as for nemo-speech.cpp.

DIR=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
# shellcheck source=./common.sh
source "$DIR/common.sh"

BIN_NAME=${TOOL_BIN:-bin/basalt}

# basalt's CMakeLists accepts exactly one capability, 12.0 or 12.1
# (cmake/target_arch.cmake), and its NVFP4 kernels need CUDA 13.
MIN_CUDA=13.0

basalt_models() { printf '%s' "${BASALT_MODELS:-qwen4exp;museglimmer}"; }

version_ge() { [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -1)" = "$2" ]; }

nvcc_version_of() { "$1" --version 2>/dev/null | sed -n 's/.*release \([0-9.]*\).*/\1/p' | head -1; }

# uv_bin finds uv: PATH first, then the user-local install its own installer
# writes. uv rather than `python3 -m venv`, because a stock Ubuntu python3 has
# no ensurepip without python3-venv, and uv needs neither.
uv_bin() {
    if have uv; then command -v uv; return; fi
    [ -x "$HOME/.local/bin/uv" ] && { printf '%s' "$HOME/.local/bin/uv"; return; }
    [ -x "$HOME/.cargo/bin/uv" ] && { printf '%s' "$HOME/.cargo/bin/uv"; return; }
}

has_sm12x() {
    have nvidia-smi || return 1
    nvidia-smi --query-gpu=compute_cap --format=csv,noheader,nounits 2>/dev/null \
        | grep -qE '^12\.[01]$'
}

# ---------------------------------------------------------------------------
# probe: release from the binary, commit from the stamp.
# ---------------------------------------------------------------------------
probe() {
    local bindir; bindir=$(tool_bin_dir)
    local path="$bindir/$BIN_NAME"

    if [ ! -x "$path" ]; then
        printf '{"present":false,"path":%s,"version":"","commit":"","source":"","stamp":"","error":""}\n' \
            "$(jstr "$path")"
        return 0
    fi

    local stamp version commit source=""
    stamp=$(stamp_read "$bindir")
    commit=$(stamp_field "$stamp" head)
    version=$("$path" --version 2>&1 | grep -oE '^v?[0-9]+\.[0-9]+[0-9.]*' | head -1)
    if [ -n "$version" ]; then
        source=binary
    elif [ -n "$commit" ]; then
        version=$commit
        source=stamp
    fi
    printf '{"present":true,"path":%s,"version":%s,"commit":%s,"source":%s,"stamp":%s,"error":""}\n' \
        "$(jstr "$path")" "$(jstr "$version")" "$(jstr "$commit")" "$(jstr "$source")" "$(jstr "$stamp")"
}

upstream() {
    emit_upstream "$(stamp_field "$(stamp_read "$(tool_bin_dir)")" head)"
}

# ---------------------------------------------------------------------------
# preflight
# ---------------------------------------------------------------------------
preflight() {
    local missing_names=() missing_pkgs=() notes=() cmds=()

    have git   || { missing_names+=("git");   missing_pkgs+=("git"); }
    have cmake || { missing_names+=("cmake"); missing_pkgs+=("cmake"); }
    if ! have c++ && ! have g++; then
        missing_names+=("a C++ compiler")
        missing_pkgs+=("build-essential")
    fi
    have python3 || { missing_names+=("python3"); missing_pkgs+=("python3"); }

    local home nv
    home=$(cuda_toolkit_home 2>/dev/null)
    if [ -z "$home" ]; then
        missing_names+=("CUDA toolkit >= $MIN_CUDA (no nvcc found)")
    else
        nv=$(nvcc_version_of "$home/bin/nvcc")
        version_ge "${nv:-0}" "$MIN_CUDA" || missing_names+=("CUDA >= $MIN_CUDA (have ${nv:-unknown} at $home)")
    fi

    if [ -z "$(uv_bin)" ]; then
        missing_names+=("uv (builds the server's Python venv)")
        cmds+=("curl -LsSf https://astral.sh/uv/install.sh | sh")
    fi

    local runnable=0
    if has_sm12x; then
        runnable=1
    else
        notes+=("no compute 12.0/12.1 device present — basalt builds for one Blackwell capability only and will not run on this host's GPUs")
    fi
    notes+=("models in this build: $(basalt_models) (BASALT_MODELS overrides)")

    local ok=1
    [ ${#missing_names[@]} -eq 0 ] || ok=0
    if [ ${#missing_pkgs[@]} -gt 0 ]; then
        local c; c=$(pkg_install_cmd "${missing_pkgs[@]}")
        [ -n "$c" ] && cmds+=("$c")
    fi

    printf '{"ok":%s,"runnable":%s,"missing":%s,"packages":%s,"commands":%s,"notes":%s}\n' \
        "$(jbool "$ok")" "$(jbool "$runnable")" \
        "$(jarr ${missing_names[@]+"${missing_names[@]}"})" \
        "$(jarr ${missing_pkgs[@]+"${missing_pkgs[@]}"})" \
        "$(jarr ${cmds[@]+"${cmds[@]}"})" \
        "$(jarr ${notes[@]+"${notes[@]}"})"
}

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

# ---------------------------------------------------------------------------
# build
#
# Align → patch → configure → compile → stage the runtime tree + venv →
# install → stamp. Upstream builds in-tree: cmake writes the executables to
# <src>/bin, which `git clean -xdf` empties, so the stage is assembled before
# anything else can touch it.
# ---------------------------------------------------------------------------
build() {
    local started=$SECONDS
    local src; src=$(tool_src_dir)
    local bindir; bindir=$(tool_bin_dir)

    if adopted; then
        die "refusing to build an adopted install ($TOOL_INSTALLED_AT) — corrallm does not write to a tree it does not own; drop installedAt to manage it here"
    fi

    unapply_patches "$src"
    local want; want=$(effective_ref)
    pinned && say "=== pinned at $want (tracking $TOOL_REF)"
    align_tree "$src" "$want" "$TOOL_URL" || die "could not align $src to $want"
    apply_patches "$src" || die "patch set does not apply to $(current_head "$src")"

    local head models stamp_now
    head=$(current_head "$src")
    models=$(basalt_models)
    stamp_now="head=$head patches=$(patch_set_hash) models=$models"

    if [ "${TOOL_FORCE:-0}" != "1" ] && [ -x "$bindir/$BIN_NAME" ] && [ "$(stamp_read "$bindir")" = "$stamp_now" ]; then
        say "up-to-date at $stamp_now; skipping build"
        printf '{"ok":true,"skipped":true,"id":%s,"head":%s,"stamp":%s,"seconds":%d,"error":""}\n' \
            "$(jstr "$(active_build)")" "$(jstr "$head")" "$(jstr "$stamp_now")" "$((SECONDS - started))"
        return 0
    fi

    local cuda_home; cuda_home=$(cuda_toolkit_home)
    [ -n "$cuda_home" ] || die "no CUDA toolkit found; basalt needs nvcc >= $MIN_CUDA"
    local uv; uv=$(uv_bin)
    [ -n "$uv" ] || die "no uv found; it builds the server's venv (curl -LsSf https://astral.sh/uv/install.sh | sh)"

    say "=== building $src (models=$models, $cuda_home/bin/nvcc $(nvcc_version_of "$cuda_home/bin/nvcc"))"
    (
    cd "$src" || exit 1
    git clean -xdf >&2

    export CUDACXX="$cuda_home/bin/nvcc"
    export PATH="$cuda_home/bin:$PATH"
    # CUDAToolkit_ROOT: cudart/cuBLAS must come from the same install as nvcc.
    # A distro CUDA 12 in /usr/lib otherwise wins FindCUDAToolkit's search and
    # links a cuBLAS that predates Blackwell (see llama.cpp.sh, 2026-10-05).
    cmake -S . -B build \
        -DCMAKE_BUILD_TYPE=Release \
        -DBASALT_MODELS="$models" \
        -DCMAKE_CUDA_COMPILER="$cuda_home/bin/nvcc" \
        -DCUDAToolkit_ROOT="$cuda_home" >&2 || exit 1
    cmake --build build --config Release --parallel "$(cpu_count)" >&2 || exit 1
    ) || die "build failed; see log"

    local stage="$src/.corrallm-stage"
    rm -rf "$stage"; mkdir -p "$stage/bin"
    local f found=0
    for f in "$src"/bin/basalt*; do
        [ -f "$f" ] && [ -x "$f" ] || continue
        cp -a "$f" "$stage/bin/"
        found=$((found + 1))
    done
    [ -x "$stage/bin/basalt" ] || die "build produced no bin/basalt under $src"
    say "  staged $found executable(s)"
    local d
    for d in serve tools data assets; do
        [ -d "$src/$d" ] && cp -a "$src/$d" "$stage/$d"
    done
    find "$stage" -name __pycache__ -type d -prune -exec rm -rf {} + 2>/dev/null

    say "=== server venv ($uv)"
    "$uv" venv --relocatable --python python3 "$stage/.venv" >&2 || die "could not create the server venv"
    if [ -f "$src/uv.lock" ] && [ -f "$src/pyproject.toml" ]; then
        # 0.8+ (upstream 6b1012efd): pyproject.toml + uv.lock replace requirements.txt;
        # upstream's own build runs `uv sync --locked --inexact`. Synced into the
        # relocatable venv above, so the build still travels as one tree.
        cp -a "$src/pyproject.toml" "$src/uv.lock" "$stage/"
        UV_PROJECT_ENVIRONMENT="$stage/.venv" "$uv" sync --project "$stage" --locked --inexact --no-dev >&2 \
            || die "could not install the server's Python requirements (uv sync)"
    else
        cp -a "$src/requirements.txt" "$stage/" 2>/dev/null
        VIRTUAL_ENV="$stage/.venv" "$uv" pip install -r "$src/requirements.txt" >&2 || die "could not install the server's Python requirements"
    fi

    local id; id=$(build_id "$head")
    install_build "$stage" "$id"
    rm -rf "$stage"
    stamp_write "$(builds_dir)/$id" "$stamp_now"
    record_toolchain "$(builds_dir)/$id" nvcc "$(nvcc_version_of "$cuda_home/bin/nvcc")"
    prune_builds

    local version=""
    [ -x "$bindir/$BIN_NAME" ] && version=$("$bindir/$BIN_NAME" --version 2>&1 | head -1)

    printf '{"ok":true,"skipped":false,"id":%s,"head":%s,"version":%s,"stamp":%s,"seconds":%d,"error":""}\n' \
        "$(jstr "$id")" "$(jstr "$head")" "$(jstr "$version")" "$(jstr "$stamp_now")" "$((SECONDS - started))"
}

case "${1:-}" in
    probe)        require_tool_root; probe ;;
    builds)       require_tool_root; builds_verb ;;
    activate)     require_tool_root; activate_verb ;;
    upstream)     require_tool_root; require_env TOOL_URL TOOL_REF; upstream ;;
    preflight)    preflight ;;
    install-deps) install_deps ;;
    build)        require_tool_root; require_env TOOL_NAME TOOL_URL TOOL_REF; build ;;
    *)            die "unknown verb: ${1:-<none>}" ;;
esac
