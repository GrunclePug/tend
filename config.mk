APP      = tend
VERSION  = 0.2.2
PREFIX  ?= /usr/local

GO       = go
GOFLAGS  = -trimpath
LDFLAGS  = -s -w -X main.Version=$(VERSION)
