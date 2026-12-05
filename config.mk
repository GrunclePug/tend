APP      = tend
VERSION  = 0.3.0
PREFIX  ?= /usr/local

GO       = go
GOFLAGS  = -trimpath
LDFLAGS  = -s -w -X main.Version=$(VERSION)
