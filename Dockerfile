# syntax=docker/dockerfile:1

# Thumbnails are generated with libvips through cgo, so the binary is dynamically linked and needs the libvips shared libraries at runtime
# The runtime image is still distroless: the libraries are copied in from a Debian stage and the final image carries them without a shell or a package manager
# It has to be the "base" variant rather than "static" because the binary needs glibc, and that glibc has to match the one the libraries were built against
# That is why all three stages are on the same Debian release: golang:*-trixie and debian:trixie-*-slim are Debian 13, as is distroless base-debian13

FROM golang:1.27.5-trixie@sha256:9e90ede802d84ae4c908cea5ebd9751386bd5c925d94e51c45b38844341e4e50 AS builder

# Set by the build workflow to stamp version information into the binary
ARG BUILD_LDFLAGS=""

RUN apt-get update && \
    apt-get install -y --no-install-recommends libvips-dev && \
    rm -rf /var/lib/apt/lists/*

WORKDIR /src

# The module files are copied on their own so the dependency download stays cached until they change
COPY go.mod go.sum ./
RUN go mod download

# .dockerignore is an allowlist, so this copies the Go source trees and nothing else
COPY . .

ENV CGO_ENABLED=1
RUN go build -ldflags "${BUILD_LDFLAGS}" -trimpath -o /out/provino ./cmd/provino

# This stage collects libvips and everything it needs into /runtime, which is the tree the final image is built from
FROM debian:trixie-20261218-slim@sha256:faa19aad47c2bab02ff384beff2e98af8a452d6a089015a639b502e123d48979 AS runtime-deps

# libvips42t64 is the libvips runtime, and the libheif AV1 encoder plugin is what makes AVIF output work
RUN apt-get update && \
    apt-get install -y --no-install-recommends \
      libvips42t64 \
      libheif-plugin-aomenc && \
    rm -rf /var/lib/apt/lists/*

COPY --from=builder /out/provino /out/provino

RUN <<'EOF'
set -eux

# libvips dlopens its format handlers from vips-modules-*, and libheif dlopens its codecs from libheif/plugins
# Neither is reachable through ldd, so they are listed explicitly and their own dependencies are resolved alongside the binary's
# AVIF and HEIC need the only libvips module that is copied: JPEG, PNG and WebP are built into libvips, and the other modules open formats provino doesn't accept, with libraries such as ImageMagick and Poppler
# ls fails, and the build with it, when either pattern matches nothing
dlopened="$(ls /usr/lib/*/vips-modules-*/vips-heif.so /usr/lib/*/libheif/plugins/*.so)"

# ldd flattens the whole dependency tree, so one pass over the service binary and the dlopened objects is the full closure
for object in /out/provino ${dlopened}; do
    ldd "${object}"
done | awk '{ for (i = 1; i <= NF; i++) if ($i ~ /^\//) { print $i; break } }' | sort -u > /tmp/closure

# --parents keeps each file at the path it was resolved from, which is what makes this work on any architecture
# The service binary is left out because the final stage copies it from the build stage, to its own path
mkdir -p /runtime
for file in $(cat /tmp/closure) ${dlopened}; do
    cp -L --parents "${file}" /runtime/
done

# Distroless images list their Debian packages in /var/lib/dpkg/status.d, where vulnerability scanners and SBOM tools look for them
# The package of every copied file is added to that list, since nothing else in the image says which version of libvips or libheif it has
# The files of each package are listed too: a scanner that finds a library no package owns compares it with the upstream releases, and reports everything Debian has already patched
records=/runtime/var/lib/dpkg/status.d
mkdir -p "${records}"
for file in $(cat /tmp/closure) ${dlopened}; do
    owner="$(dpkg -S "$(readlink -f "${file}")")"
    package="${owner%%:*}"
    if [ ! -e "${records}/${package}" ]; then
        dpkg-query --status "${package}" > "${records}/${package}"
        dpkg-query --control-show "${package}" md5sums > "${records}/${package}.md5sums"
    fi

    # Libraries are copied under the name of the symlink that programs load them by, which the package's own list doesn't have
    path="$(readlink -f "$(dirname "${file}")")/$(basename "${file}")"
    printf '%s  %s\n' "$(md5sum < "${file}" | cut -d ' ' -f 1)" "${path#/}" >> "${records}/${package}.md5sums"
done

# The dynamic loader is the one file left to the base image, since every binary in it is launched through that copy
rm -f /runtime/lib64/ld-linux-*.so.* /runtime/lib/ld-linux-*.so.*

# Both images have a merged /usr, where /lib and /lib64 are symlinks into it, but `cp --parents` recreates the path it was given, so most of the tree above landed in a real /runtime/lib
# The final stage copies this tree onto the base image, and BuildKit fails that copy rather than following a symlink into a directory, so the same merge is applied here
# The loader looks in /usr/lib/<triplet> as well as /lib/<triplet>, so nothing has to be linked back
for dir in lib lib64; do
    test -d "/runtime/${dir}" || continue
    mkdir -p "/runtime/usr/${dir}"
    cp -a "/runtime/${dir}/." "/runtime/usr/${dir}/"
    rm -rf "/runtime/${dir}"
done

# The working directory the default file-system storage writes into, owned by the user the image runs as
install -d -o 65532 -g 65532 /runtime/var/lib/provino
EOF

FROM gcr.io/distroless/base-debian13:nonroot@sha256:90ec1ffea069bc956aefca8e868eaf22db7126950e25fc63913c07a5c518ec75

# Ownership is preserved from the stage above
COPY --from=runtime-deps /runtime /
COPY --from=builder /out/provino /bin/provino

USER nonroot
WORKDIR /var/lib/provino

# The service checks itself, since a distroless image has no shell and no HTTP client to do it with
# It reads the port, and whether to use TLS, from the same configuration as the service, so the check needs no changes when they do
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 \
    CMD [ "/bin/provino", "healthcheck" ]

ENTRYPOINT [ "/bin/provino" ]
