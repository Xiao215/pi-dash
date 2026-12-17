package main

import (
	"fmt"
	"log"
	"os"

	"github.com/Xiao215/pi-dash/internal/agent"
	"github.com/Xiao215/pi-dash/internal/config"
	"github.com/Xiao215/pi-dash/internal/notify"
	"github.com/Xiao215/pi-dash/internal/passwd"
	"github.com/Xiao215/pi-dash/internal/store"
	"github.com/Xiao215/pi-dash/internal/system"
	"github.com/Xiao215/pi-dash/internal/watch"
	"github.com/Xiao215/pi-dash/internal/web"
)

func main() {
	log.SetFlags(0)
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "passwd":
			os.Exit(passwd.Main(os.Args[2:]))
		case "version", "-v", "--version":
			fmt.Printf("pi-dash (static %s)\n", web.StaticVersion())
			return
		case "-h", "--help", "help":
			fmt.Println("Usage: pi-dash [passwd [--remove] | version]")
			return
		}
	}

	store.Prune()
	system.Start()
	notify.Start()
	watch.Start()
	if config.Get().Assistant {
		agent.Start()
	}
	if err := web.Serve(); err != nil {
		log.Fatalf("ERROR main: %v", err)
	}
}
