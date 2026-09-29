# Changelog

Release notes are split into one file per release in the
[changelog/](changelog/) directory, named after the release tag,
for example [changelog/v271.md](changelog/v271.md).

## Unreleased (this fork)

- The Performance tab's GPU process list now shows the docker container name
  for each process, when the docker CLI is available on the host
  llama-swap runs on. Processes outside a container are left blank.
