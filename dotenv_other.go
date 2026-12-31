//go:build !windows

package main

// NOTE: On Windows, project environment loading must wait for PSEC routing.
import _ "github.com/joho/godotenv/autoload"
