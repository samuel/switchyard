// Package sftp implements vfs over SFTP version 3 on SSH.
//
// The SFTP client is this package's own: requests are pipelined over one session per FS,
// and the OpenSSH extensions posix-rename, hardlink, fsync, limits, copy-data,
// check-file, and users-groups-by-id are used when the server offers them. Sessions of
// one site share an SSH connection, which redials with backoff after it breaks.
//
// Settings come from ssh_config files for the site's host. Host keys are checked against
// known_hosts; unknown or changed keys, passwords, passphrases, and keyboard-interactive
// challenges are asked through the registry.Prompter. A password or passphrase stored
// in the keychain under secret.SiteRef is tried before asking.
//
// Writes go to a hidden temporary file that is fsynced and renamed over the destination
// on Close; writes at an offset (resumes) change the file in place.
package sftp
