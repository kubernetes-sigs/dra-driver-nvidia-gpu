# Copyright The Kubernetes Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#    http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Match the docs toolchain in netlify.toml.
FROM golang:1.25.0-bookworm AS go
FROM node:20.20.2-bookworm-slim

COPY --from=go /usr/local/go /usr/local/go
ENV PATH="/usr/local/go/bin:${PATH}" \
    HOME=/tmp

ARG TARGETARCH
RUN set -eu; \
    apt-get update; \
    apt-get install --yes --no-install-recommends ca-certificates curl git; \
    rm -rf /var/lib/apt/lists/*; \
    hugo_version=0.157.0; \
    case "$TARGETARCH" in \
        amd64) checksum=5b2fdfe4646a48ee98107035024fd6640299bff31c4486c259eeeb9f4c822492 ;; \
        arm64) checksum=398efd55428589b928afc65df2410f97efc83608f7a3324d1435196f17adaa0a ;; \
        *) echo "Unsupported Hugo architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    archive=$(mktemp); \
    curl -fsSL --retry 3 -o "$archive" \
        "https://github.com/gohugoio/hugo/releases/download/v${hugo_version}/hugo_extended_${hugo_version}_linux-${TARGETARCH}.tar.gz"; \
    printf '%s  %s\n' "$checksum" "$archive" | sha256sum --check; \
    tar -xzf "$archive" -C /usr/local/bin hugo; \
    rm "$archive"

# Mount the repository at /workspace so Hugo can read demo/ and Git history.
WORKDIR /workspace/site
USER node
# Pass bash to docker run for an interactive shell in site/.
CMD ["sh", "-ec", "npm ci && exec npm run build"]
