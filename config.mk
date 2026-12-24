APP      = wormhole
VERSION  = 0.1.0
PREFIX  ?= /usr/local

GO       = go
LDFLAGS  = -s -w -X main.Version=$(VERSION)

# Arguments for `make run`, for example: make run ARGS="send notes.txt"
ARGS    ?= --help

# Directory holding the reference Python client and servers, for `make interop`.
WORMHOLE_PY ?=
