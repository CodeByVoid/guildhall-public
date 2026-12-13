// Package procwatch manages executor process lifecycles (idle reaping, hibernation/resume,
// live inventory snapshots for P18 / GetHubStatus) and watches active executor process trees
// to detect and kill heavy build tools started outside guild-buildd.
//
// Spec: Master Plan 5.3, 12.2, Part 20 R19 / C14, Part 21.4–21.5; Dev Plan §3.4, §3.7, §16.1, §19.4;
// built by WP-104 (Dev Plan §22).
package procwatch
