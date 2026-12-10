#!/bin/sh
# Compile the XDP programs with clang in a container.
#
# The host does not need clang: the build runs in an Alpine container with
# llvm/clang and the libbpf headers. The resulting object is embedded into
# pkg/xdp.
set -e

repo=$(cd "$(dirname "$0")/.." && pwd)
out="$repo/pkg/xdp/xdp_dnat_bpfel.o"

docker run --rm -v "$repo:$repo" -w "$repo" \
	-e HOST_UID="$(id -u)" -e HOST_GID="$(id -g)" \
	alpine:3.20 sh -c '
	set -e
	apk add --no-cache clang llvm libbpf-dev linux-headers >/dev/null
	mkdir -p pkg/xdp
	clang -O2 -g -target bpfel -Wall -c bpf/xdp_dnat.c -o pkg/xdp/xdp_dnat_bpfel.o
	# the container runs as root; hand the artifacts back to the caller
	chown "$HOST_UID:$HOST_GID" pkg/xdp pkg/xdp/xdp_dnat_bpfel.o
' || exit 1

echo "built $out"
