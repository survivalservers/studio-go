module github.com/survivalservers/studio-go/nakama

// The Go version and every module Nakama also uses must be exactly Nakama's (here v3.42.0's go.mod): a plugin
// whose shared packages differ from the server's is refused when Nakama loads it.
go 1.27.3

require (
	github.com/heroiclabs/nakama-common v1.49.0
	google.golang.org/protobuf v1.36.12 // indirect
)
