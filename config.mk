# tend version
VERSION = 0.1.0

# paths
PREFIX = /usr/local

# flags
GOFLAGS = -trimpath
LDFLAGS = -s -w -X main.Version=${VERSION}

# compiler
GO = go
