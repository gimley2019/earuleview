package main

// The pages this app serves travel INSIDE the binary.
//
// They used to be read from whatever "templates" meant in the working directory.
// In x5bin that directory is shared with every other app deployed there, and the
// sharing broke things two ways:
//
//   Loudly — an app that globs templates/*.html parses its neighbours' pages too,
//   and inherits their template functions. A thetamodeler deploy died with
//   `function "fmtPL" not defined` on one of posmonitor's pages.
//
//   Silently, which is worse — page names repeat across apps. index.html belongs
//   to four of them, all different. One shared directory means the last deploy
//   wins and the rest render somebody else's page with no error at all.
//
// Embedding removes the shared directory from the picture entirely, and means the
// pages can never fall out of step with the binary that renders them. Deploying
// is one file.

import "embed"

//go:embed templates/*.html
var builtinPages embed.FS
