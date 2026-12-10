---
title: Contribute to Docs
linkTitle: Docs
weight: 15
description: Build and preview this site locally.
---

The site lives in
[`site/`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/tree/main/site)
and is built with [Hugo](https://gohugo.io/) (the extended build) and the
[Docsy](https://www.docsy.dev/) theme.

Follow the [documentation style guide]({{< relref "/contribute/style-guide" >}}) when writing or reviewing pages, procedures, and examples.

## Quick start

You need [Hugo (extended)](https://gohugo.io/installation/),
[Go](https://go.dev/doc/install), [Node.js](https://nodejs.org/) (which
provides `npm`), and [Git](https://git-scm.com/downloads) installed. The versions on your machine should meed the minium required versions listed in
[`netlify.toml`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/netlify.toml).

```bash
git clone https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu.git
cd dra-driver-nvidia-gpu/site
npm ci          # one-time; installs the locked site build dependencies
npm run serve   # http://localhost:1313, live-reload, drafts visible
```

Pagefind creates its search index after Hugo finishes, so search is not
available from the live-reload server. To build the site with drafts and future
content, create the Pagefind index, and start a local server for testing search,
run:

```bash
npm run preview-search
```

Open the URL printed by Pagefind. Stop the server with `Ctrl+C`. Re-run the
command after changing content that you want to test in search.

To build a single version for preview, run this command from `site/`.

```bash
npm run build   # Hugo output and Pagefind index written to ./public
```

## Updating docs for a release

Update the docs on the branch that will be tagged. The versioned site builds the numbered docs from that tag.

1. Update [Install]({{< relref "/docs/install" >}}) if the procedure changed.
2. Update [Upgrade]({{< relref "/docs/upgrade" >}}) with the supported upgrade paths.
3. Update the concepts and guides that describe behavior that changed in the release.

Follow the [release process](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/RELEASE.md) to tag the release and publish it.

## Publishing versioned docs

Netlify rebuilds the docs on every push to `main`.
Each production build updates `/dev/` from its `main` checkout and fetches the tags for the numbered docs.
When a build sees a new stable tag, it adds `/X.Y.Z/` and updates `/docs/` if the tag is the highest stable version.
If the build fetches tags before the new tag exists, the next production build picks it up.
A maintainer can also use **Trigger deploy** in Netlify after tagging.

### Publish a docs correction

1. Start a docs branch from the driver tag, such as `v0.6.0`. If the release already has corrections, start from its latest docs tag instead.
2. Review the docs fix on that branch and tag the corrected commit `docs-0.6.0-1`. Increment the final number for each subsequent correction.
3. Push the docs tag. The next production build uses the highest correction number for `/0.6.0/`. If `0.6.0` is the default release, `/docs/` gets the same correction.
4. Open the numbered site after the deployment and verify that it shows the correction.

## Using version site variables in docs

The versioned build sets these parameters.
Local builds and pull request previews use the defaults in [`site/hugo.toml`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/site/hugo.toml).

| Param | Example value | Use for |
| --- | --- | --- |
| `driver_version` | `0.5.1` | Helm `--version` flags and chart versions in prose |
| `driver_release_tag` | `v0.5.1` | The release tag in prose |
| `driver_source_ref` | `v0.5.1`, `docs-0.5.1-1`, or a commit SHA | GitHub links to manifests, values, and examples |

The development site uses its source commit for examples and the latest stable tag for versioned Helm commands.

Do not hardcode version strings in docs content unless you are calling out behavior that is specific to a particular driver version (for example an upgrade note that applies only when moving from `0.3.x` to `0.4.0`).

Reference the param with the Docsy `param` shortcode.

In prose:

```text
Install driver release {{</* param driver_release_tag */>}} with chart version {{</* param "driver_version" */>}}.
```

In a fenced code block:

```text
helm install dra-driver-nvidia-gpu oci://registry.k8s.io/dra-driver-nvidia/charts/dra-driver-nvidia-gpu \
    --version {{</* param "driver_version" */>}} \
    --create-namespace \
    --namespace dra-driver-nvidia-gpu \
    --set gpuResourcesEnabledOverride=true
```

For a link to a source file, place `{{</* param driver_source_ref */>}}` in the GitHub URL after `/blob/`.

[`values.yaml`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/{{< param driver_source_ref >}}/deployments/helm/dra-driver-nvidia-gpu/values.yaml)

When adding syntax examples to this contribute page, escape shortcode delimiters in `text` code blocks (`{{</* ... */>}}`) so Hugo shows the source literally instead of substituting the current version.

## Build the versioned site locally

From the repository root, fetch tags from the upstream repository and build into a new directory.
The build uses the highest stable tag for the default docs at `/docs/`.

```bash
git fetch --tags https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu.git
output="$(mktemp -d)/docs"
bash site/scripts/build-versions.sh "$output" http://localhost:8000/
python3 -m http.server 8000 --directory "$output"
```

Open `http://localhost:8000/` and use the version menu to switch between the stable docs, a tagged release, and development docs.

## Where to look for more details

| If you need to know… | Look at |
| --- | --- |
| Hugo / Go / Node versions used for Netlify builds | [`netlify.toml`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/netlify.toml) |
| Minimum Hugo version enforced locally, plus all site configuration | [`site/hugo.toml`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/site/hugo.toml) |
| Docsy theme version this site pins | [`site/go.mod`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/site/go.mod) |
| npm scripts and PostCSS dependencies | [`site/package.json`](https://github.com/kubernetes-sigs/dra-driver-nvidia-gpu/blob/main/site/package.json) |
| How to install Hugo on any OS (use the extended build) | [Hugo installation docs](https://gohugo.io/installation/) |
| Docsy theme prerequisites, configuration, and authoring guide | [Docsy documentation](https://www.docsy.dev/docs/) |
