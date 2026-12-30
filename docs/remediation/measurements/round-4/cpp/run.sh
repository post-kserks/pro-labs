#!/bin/bash
# Run from the repository root with CMake in PATH. Supply external source
# directories explicitly, so no download or local client/build is required.
set -euo pipefail
out=$1
tmp=$2
gtest=$3
ftxui=$4
cmake -S "$gtest" -B "$tmp/gtest-build" -DCMAKE_BUILD_TYPE=Release -DBUILD_GMOCK=OFF -DCMAKE_INSTALL_PREFIX="$tmp/gtest-install" > "$out/gtest-configure.log" 2>&1
cmake --build "$tmp/gtest-build" --target install --parallel 2 > "$out/gtest-build.log" 2>&1
cmake -S client -B "$tmp/release" -DCMAKE_BUILD_TYPE=Release -DBUILD_TESTING=ON -DCMAKE_PREFIX_PATH="$tmp/gtest-install" -DFETCHCONTENT_SOURCE_DIR_FTXUI="$ftxui" > "$out/configure.log" 2>&1
cmake --build "$tmp/release" --target vaultdb-tests --parallel 2 > "$out/build-tests.log" 2>&1
ctest --test-dir "$tmp/release" --no-tests=error --output-on-failure | tee "$out/ctest.log"
cmake --build "$tmp/release" --parallel 2 > "$out/build-all.log" 2>&1
