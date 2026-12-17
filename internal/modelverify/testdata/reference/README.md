# Reference signatures

Copied unchanged from the OpenSSF model-signing project
(https://github.com/sigstore/model-transparency, Apache-2.0), commit
a8f6a4f143ac4b5da663d005f27f66b953d54dba, `scripts/tests/`:

- `certificate/` is `v1.1.0-certificate/`: signed with `model_signing sign certificate`; the bundle
  carries the signing and intermediate certificates. `ca-cert.pem` is `keys/certificate/ca-cert.pem`,
  the root the upstream test trusts.
- `sigstore/` is `v1.1.0-sigstore/`: signed keylessly on the public Sigstore instance by
  `stefanb@us.ibm.com`, OIDC issuer `https://sigstore.verify.ibm.com/oauth2`.

Both signatures ignore `ignore-me` and `model.sig`.

`sigstore-trusted-root.json` is the public Sigstore trusted root, fetched through TUF
(`trusted_root.json` from sigstore-go's default TUF repository) on 2026-12-17.
