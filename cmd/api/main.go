package main

import (
	"fmt"
	"os"

	"github.com/joho/godotenv"
	
	"github.com/bigmohyy/ticketsmaster-clone/internal/platform/config"
)

func main() {
	_ = godotenv.Load() // loads .env if present; ignored when missing (e.g. in production)

	cfg, err := config.Load()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("%+v\n", cfg)
}