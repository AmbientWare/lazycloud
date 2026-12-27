# Public SDK and CLI

`lazycloud` owns what users import and the `lazycloud` command.

- Import no other package in this repository.
- Transport clients live in `clients`, bound workflows in `session`, public
  commands in `cli`. Pass clients in explicitly. Clients raise `ApiError`;
  translate it once into a typed operation error and keep its cause.
- `programs` holds one owner per kind of program: a Python module, loaded in
  process, and a Go main package, built and asked to describe itself. Each
  gives the same `WorkloadDefinition`s; commands and sessions never touch a
  language or a callable. `programs/languages.py` holds the one record of each
  language, from which commands take their options, defaults and help. A program's description can hold registry
  credentials: never print it or leave it on disk.
- `client_export` writes the packages of `lazycloud app export`. `contracts`
  reads what the deployed workloads take and return, `schemas` turns their
  JSON Schemas into types, and each language is one writer of files over
  those. Python packages call through `client_handles`, Go packages through
  `go/exported.go`.
- An image's context and digest cover its manifests and declared local
  dependencies, not the project's own source. Refuse a dependency path
  outside the project root.
- Source sync always applies the baseline exclusions, secrets included, and
  never sends the project's own `.lazycloud/`, where a built program goes in
  the archive. Archives keep files' mode bits. Only public sync entry points
  create a missing `.lazycloudignore`; collection helpers and image builds
  write nothing into source or dependency directories.
- Examples under `_examples` use only the public SDK and CLI and match the
  docs. EXAMPLES.md covers the catalog.
- The skills and rules `lazycloud stack` installs live in the public
  `lazycloud-connector` repository, pinned as the submodule
  `src/lazycloud/_guidance`. A new checkout runs
  `git submodule update --init`; edit them there, then move the pin.
