#!/usr/bin/env bash
# Signs testdata/model with the OpenSSF reference tool (model-signing on PyPI),
# writing testdata/model.sig and testdata/model.pub. The private key lives in
# a temporary directory and is deleted; regenerate both files together.
#
#   pip install 'model-signing==1.1.1' certifi pyOpenSSL
#   internal/modelverify/testdata/make-reference.sh
#
# Without a pip that may install packages, set MODEL_SIGNING to another way
# of starting the tool, e.g. after `pip3 install --target <dir> ...`:
#   MODEL_SIGNING="env PYTHONPATH=<dir> python3.13 -m model_signing" make-reference.sh
set -euo pipefail
read -r -a tool <<<"${MODEL_SIGNING:-model_signing}"
cd "$(dirname "$0")"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
openssl ecparam -name prime256v1 -genkey -noout -out "$tmp/model.key"
openssl ec -in "$tmp/model.key" -pubout -out model.pub
"${tool[@]}" sign key model --private_key "$tmp/model.key" --signature model.sig
"${tool[@]}" verify key model --public_key model.pub --signature model.sig
