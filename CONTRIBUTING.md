# Contributing

Bug reports and stuck resources the tool gets wrong are the most useful contributions. Use the [issue forms](https://github.com/efekaya-devops/crossplane-doctor/issues/new/choose), and remove subscription IDs, account IDs and secrets from the output you paste.

For a pull request:

1. Open an issue first if the change is bigger than a small fix.
2. Go 1.22 or later. Run `go vet ./...` and `go test ./...`; CI runs the same.
3. Add a test that fails without your change.
4. Keep the safety rule: nothing is written to a cluster or a file without `--apply`.

AWS and GCP have had less live testing than Azure, so results from those clouds are very welcome.
