![GoKubeDownscaler Logo](./logo/kubedownscaler-name-light.svg)

<!-- markdownlint-disable line-length -->

<a target="_blank" href="/../../releases/" title="GitHub Release"><img alt="GitHub Release" src="https://img.shields.io/github/v/release/caas-team/GoKubeDownscaler?style=flat"></a>
<a target="_blank" href="./LICENSE" title="GitHub License"><img alt="GitHub License" src="https://img.shields.io/github/license/caas-team/GoKubeDownscaler?style=flat"></a>
<a target="_blank" href="/../../graphs/contributors" title="Contributors"><img alt="Contributors" src="https://img.shields.io/github/contributors/caas-team/GoKubeDownscaler?style=flat"></a>
<a target="_blank" href="/../../stargazers" title="Stars"><img alt="Stars" src="https://img.shields.io/github/stars/caas-team/GoKubeDownscaler?style=flat"></a>
<a target="_blank" href="https://artifacthub.io/packages/helm/py-kube-downscaler/go-kube-downscaler" title="ArtifactHub"><img alt="go-kube-downscaler" src="https://img.shields.io/endpoint?url=https://artifacthub.io/badge/repository/go-kube-downscaler"></a>
<a target="_blank" href="https://inviter.co/kube-downscaler" title="Slack Workspace"><img alt="Slack Workspace" src="https://img.shields.io/badge/slack-kube--downscaler-dark_green?style=flat&logo=slack"></a>
<a href="https://landscape.bundesverband-green-software.de/" target="_blank" rel="noopener noreferrer">
<img src="https://raw.githubusercontent.com/bundesverband-green-software/landscape/refs/heads/main/badges/kubernetes.svg" alt="Green Software Landscape">
</a>

<!-- markdownlint-enable line-length -->

A horizontal autoscaler for Kubernetes workloads,
saving cloud costs by scaling workloads down after hours.
This is a golang port and successor of the popular [(py-)kube-downscaler](https://github.com/caas-team/py-kube-downscaler)
with improvements and quality of life changes.

## Documentation and Guides

The documentation and guides can be found on [our website](https://kube-downscaler.io).

An offline copy of the documentation and blogs can be found in [`website/content`](./website/content) and [`website/blog`](./website/blog).
In there are Markdown files which can be viewed in any text editor or inside of a Markdown Viewer.

## Installation

Installation is done via the [Helm Chart](./deployments/chart/).
Information on how to install the Downscaler is on [our website](https://kube-downscaler.io/guides/getting-started/installation).

### Missing Features

GoKubeDownscaler is now GA.
This means that the core py-kube-downscaler features are all present, though there’s a chance we might have missed something
You can find a list of the known-missing features [under the `missing feature` label](/../../labels/missing%20feature).
If you think that any other features are missing, or you have an idea for a new feature, feel free to open an [Issue](/../../issues/).

## Developing

This section covers the basics of developing on this repo, a more detailed guide can be found on [our website](https://kube-downscaler.io/contributing/developing).

Please read the [contribution manifest](./CONTRIBUTING.md).

### Cloning the Repository

```bash
git clone https://github.com/caas-team/GoKubeDownscaler.git
cd GoKubeDownscaler
```

### Setting up Pre-Commit

```bash
brew install pre-commit
pre-commit install
brew install golangci-lint
brew install gofumpt
```

### Testing the Downscaler

#### Running the Unit Tests

```bash
go test -v --cover ./...
```

#### Running the Downscaler Locally

The downscaler can be run locally by specifying a kubeconfig to use.
The kubeconfig should have at least the permissions as the Helm Charts [role.yaml](./deployments/chart/templates/role.yaml).
The downscaler will use the current-context in the kubeconfig.

```bash
go run -k=path/to/kubeconfig # ... additional configuration
```

### Testing the Website

#### Installing Dependencies

```bash
npm install --prefix website
```

#### Running It Locally

```bash
npm run --prefix website start
```

after that the website is available on `localhost:3000/GoKubeDownscaler`
