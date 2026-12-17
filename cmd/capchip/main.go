// capchip reads the state of the capture card's chip and switches the card's
// HDMI hot-plug line, so the video source sees its screen unplugged and
// plugged back in. See package internal/capchip for what it can and cannot do.
package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"time"

	"neokvm/internal/capchip"
)

const usage = `usage: capchip [--video-dev DEV] COMMAND

  find                 show the card's HID interface. Sends nothing to the card
  status [--all]       read the chip registers. Never writes
  hpd low [--rx] --confirm
                       pull the hot-plug line low: the source sees no screen
  hpd high [--rx] --confirm
                       set the hot-plug line high again
  hpd pulse [--rx] [--low DUR] --confirm
                       low, wait DUR (default 2s), high

  --rx also switches the hot-plug bit of the chip's HDMI receiver (0xE000
  bit 0). That register takes four writes, which the card's own firmware can
  disturb, so the tool reads it back and repeats the write if needed.

The HID interface is found from the video device. Exit status: 0 done,
1 fault, 2 refused or bad usage.
`

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	fs := flag.NewFlagSet("capchip", flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	videoDev := fs.String("video-dev", "/dev/video0", "video device of the capture card")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fs.Usage()
		return 2
	}

	sub := flag.NewFlagSet(rest[0], flag.ContinueOnError)
	sub.Usage = fs.Usage
	all := sub.Bool("all", false, "also read the HDMI receiver register")
	confirm := sub.Bool("confirm", false, "required for any write")
	low := sub.Duration("low", 2*time.Second, "time the line stays low in a pulse")
	rx := sub.Bool("rx", false, "also switch the HDMI receiver's hot-plug bit")

	var action string
	switch rest[0] {
	case "find", "status":
		if err := sub.Parse(rest[1:]); err != nil || sub.NArg() != 0 {
			fs.Usage()
			return 2
		}
	case "hpd":
		if len(rest) < 2 {
			fs.Usage()
			return 2
		}
		action = rest[1]
		if action != "low" && action != "high" && action != "pulse" {
			fs.Usage()
			return 2
		}
		if err := sub.Parse(rest[2:]); err != nil || sub.NArg() != 0 {
			fs.Usage()
			return 2
		}
		if !*confirm {
			fmt.Fprintln(os.Stderr, "refused: hpd changes the card's state, add --confirm")
			return 2
		}
	default:
		fs.Usage()
		return 2
	}

	dev, err := capchip.Find("/sys", *videoDev)
	if err != nil {
		return fail(err)
	}
	fmt.Println("card:", dev)
	if rest[0] == "find" {
		return 0
	}

	t, err := capchip.Open(dev.Path)
	if err != nil {
		return fail(err)
	}
	defer t.Close()
	chip := capchip.New(t)

	switch {
	case rest[0] == "status":
		s, err := chip.Status(*all)
		if err != nil {
			return fail(err)
		}
		fmt.Println(s)
	case action == "pulse":
		if err := chip.Pulse(*low, *rx); err != nil {
			return fail(err)
		}
		fmt.Printf("hot-plug line pulled low for %s and set high again\n", *low)
	default:
		ch, err := chip.SetHPD(action == "high", *rx)
		fmt.Println(ch)
		if err != nil {
			return fail(err)
		}
		if !ch.Changed() {
			fmt.Printf("hot-plug line was already %s, nothing written\n", action)
		} else {
			fmt.Printf("hot-plug line is now %s\n", action)
		}
	}
	return 0
}

func fail(err error) int {
	fmt.Fprintln(os.Stderr, "capchip:", err)
	if errors.Is(err, capchip.ErrRefused) {
		return 2
	}
	return 1
}
