
BINARY_NAME=jobrunner
GOOS:=$(shell go env GOOS)
GOARCH:=$(shell go env GOARCH)
BIN=bin/

build: 
	go build -ldflags "-X main.Version=$(shell git describe --tags --always --dirty)" -o ${BIN}/jobrunner${SFX}  cmd/jobrunner/jobrunner.go
	go build -o ${BIN}/waitforfile${SFX} cmd/waitforfile/waitforfile.go 

linux:
	 $(MAKE) GOARCH=amd64 GOOS=linux SFX="-linux" build
win:
	 $(MAKE) GOARCH=amd64 GOOS=windows SFX=".exe" build 

test:
	go test -race ./cmd/jobrunner

clean:
	go clean
	rm -f ${BIN}/*
