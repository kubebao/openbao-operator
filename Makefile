# Image URL to use all building/pushing image targets
IMG ?= controller:latest

# OPERATOR_VERSION is injected into the controller/provisioner Deployments.
# This is used by the controller to derive version-matched helper images.
OPERATOR_VERSION ?= 0.0.0

# CONTAINER_TOOL defines the container tool to be used for building images.
# Be aware that the target commands are only tested with Docker which is
# scaffolded by default. However, you might want to replace it to use other
# tools. (i.e. podman)
CONTAINER_TOOL ?= docker

# Setting SHELL to bash allows bash commands to be executed by recipes.
# Options are set to exit when a recipe line exits non-zero or a piped command fails.
SHELL = /usr/bin/env bash -o pipefail
.SHELLFLAGS = -ec

# Use vendored dependencies for deterministic/reproducible Go builds.
GOFLAGS_VENDOR ?= -mod=vendor

include mk/general.mk
include mk/ci.mk
include mk/development.mk
include mk/build.mk
include mk/deploy.mk
include mk/dependencies.mk
