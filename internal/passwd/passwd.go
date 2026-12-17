package passwd

import (
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"

	"golang.org/x/term"

	"github.com/Xiao215/pi-dash/internal/auth"
	"github.com/Xiao215/pi-dash/internal/config"
)

var (
	rePasswordHash = regexp.MustCompile(`(?m)^password_hash\s*=.*$`)
	reServerHeader = regexp.MustCompile(`(?m)^\[server\]\s*$`)
)

// WriteHash updates or inserts password_hash in the config file.
func WriteHash(value string) error {
	cfgPath := config.Get().ConfigFile
	data, err := os.ReadFile(cfgPath)
	text := "[server]\n"
	if err == nil {
		text = string(data)
	} else if !os.IsNotExist(err) {
		return err
	}
	line := fmt.Sprintf(`password_hash = "%s"`, value)
	if loc := rePasswordHash.FindStringIndex(text); loc != nil {
		text = text[:loc[0]] + line + text[loc[1]:]
	} else if loc := reServerHeader.FindStringIndex(text); loc != nil {
		text = text[:loc[0]] + "[server]\n" + line + text[loc[1]:]
	} else {
		text = "[server]\n" + line + "\n\n" + text
	}
	return os.WriteFile(cfgPath, []byte(text), 0o600)
}

func readPassword(prompt string) (string, error) {
	fmt.Fprint(os.Stdout, prompt)
	b, err := term.ReadPassword(int(os.Stdin.Fd()))
	fmt.Fprintln(os.Stdout)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// Main runs the interactive password CLI (`pi-dash passwd [--remove]`).
func Main(args []string) int {
	cfgPath := config.Get().ConfigFile
	if slices.Contains(args, "--remove") {
		if err := WriteHash(""); err != nil {
			if errors.Is(err, os.ErrPermission) {
				fmt.Printf("Can't write %s. Run this as the user pi-dash runs as.\n", cfgPath)
			} else {
				fmt.Printf("Error writing %s: %v\n", cfgPath, err)
			}
			return 1
		}
		fmt.Printf("Password removed from %s.\n", cfgPath)
	} else {
		first, err := readPassword("New dashboard password: ")
		if err != nil {
			fmt.Printf("Error reading password: %v\n", err)
			return 1
		}
		if len(first) < 8 {
			fmt.Println("Use at least 8 characters.")
			return 1
		}
		second, err := readPassword("Again: ")
		if err != nil {
			fmt.Printf("Error reading password: %v\n", err)
			return 1
		}
		if second != first {
			fmt.Println("The two don't match; nothing changed.")
			return 1
		}
		hash, err := auth.HashPassword(first)
		if err != nil {
			fmt.Printf("Error hashing password: %v\n", err)
			return 1
		}
		if err := WriteHash(hash); err != nil {
			if errors.Is(err, os.ErrPermission) {
				fmt.Printf("Can't write %s. Run this as the user pi-dash runs as.\n", cfgPath)
			} else {
				fmt.Printf("Error writing %s: %v\n", cfgPath, err)
			}
			return 1
		}
		fmt.Printf("Saved (as a hash) in %s.\n", cfgPath)
	}
	if os.Getenv("PIDASH_INSTALLING") == "" {
		fmt.Println("Apply it with: sudo systemctl restart pi-dash")
	}
	return 0
}
