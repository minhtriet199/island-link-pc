// island-link-pc: the PC side of Island Link (talks to the island-link-android phone app).
//
//	island-link-pc serve    run the link (island-link.service starts it at login)
//	island-link-pc pair     make a one-time pairing code and show it as a QR
//	island-link-pc status   print the link state as JSON
//	island-link-pc send [file…]         send files to the phone; without one a file picker opens
//	island-link-pc update-phone <apk>   offer a new phone app; the phone asks before installing
package main

import (
	"fmt"
	"os"
)

const version = "0.4.0"

// port the phone connects to (TLS). Same Wi-Fi only for now.
const port = 47800

func main() {
	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "serve":
		err = serve()
	case "pair":
		err = pairCmd(len(os.Args) > 2 && os.Args[2] == "--uri")
	case "status":
		err = statusCmd()
	case "send":
		err = sendCmd(os.Args[2:])
	case "update-phone":
		if len(os.Args) < 3 {
			err = fmt.Errorf("usage: island-link-pc update-phone <app-release.apk>")
		} else {
			err = updatePhoneCmd(os.Args[2])
		}
	case "version", "--version":
		fmt.Println("island-link-pc", version)
	default:
		fmt.Fprintln(os.Stderr, "usage: island-link-pc [serve|pair [--uri]|status|send [file…]|update-phone <apk>|version]")
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "island-link-pc:", err)
		os.Exit(1)
	}
}
