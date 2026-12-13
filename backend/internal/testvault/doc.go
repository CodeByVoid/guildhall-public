// Package testvault implements Guild Hall's devinfo test-account vault validator
// (`test-accounts/<app>.sops.yaml` manifest, credentials.yaml indexing, and SOPS
// age recipient verification) and the upload-only signer decryption gate that
// restricts decryption strictly to `upload` jobs submitting store review notes.
//
// Component: C17 signer / devinfo / testvault
// Spec: Master Plan Part 23.17 [PROP-A17], Part 22.5, 22.7, 22.11; Dev Plan §21, §22 WP-517.
// Built by: WP-517.
package testvault
