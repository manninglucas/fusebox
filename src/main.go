package main

import (
	"flag"
	"log"

	"github.com/hanwen/go-fuse/v2/fs"
)

var debug = flag.Bool("debug", false, "print debug data")

type FuseboxRoot struct {
	fs.Inode
}

func main() {
	flag.Parse()
	if len(flag.Args()) < 1 {
		log.Fatal("Usage:\n  fusebox MOUNTPOINT")
	}

	opts := &fs.Options{}
	opts.Debug = *debug
	server, err := fs.Mount(flag.Arg(0), &FuseboxRoot{}, opts)
	if err != nil {
		log.Fatalf("Mount failed: %v", err)
	}

	server.Wait()
}
