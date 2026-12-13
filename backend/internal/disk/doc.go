// Package disk monitors free space on the hub data volume via statfs every 10 minutes (and
// before build jobs), driving the five thresholds of Master Plan 12.6 (70/80/85/90/95%).
//
// Spec: Master Plan 12.6, Part 20 C21; Dev Plan §3.4, §3.14, §5.1; built by WP-023 (Dev Plan §22).
package disk
