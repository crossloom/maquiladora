## what

brief summary of the change.

## why

problem solved or design reason.

## verification

- `go vet ./...`
- `go tool mage test`, with all servers in `bin/`
- the same tests as root, if accounts or permissions are involved
- a test that fails without the change
