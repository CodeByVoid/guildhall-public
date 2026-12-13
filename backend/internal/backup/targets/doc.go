// Package targets implements off-site backup target drivers (external_disk, nas, s3, git)
// with ordered connectivity checks, streaming object I/O, and secret scrubbing (R41).
//
// Spec: Master Plan 11.7, Part 20 C22; Dev Plan §3.4 backup/targets; built by WP-124 / WP-189.
package targets
