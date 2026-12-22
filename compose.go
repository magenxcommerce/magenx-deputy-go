package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"os/exec"
	"syscall"
)

// compose runs docker compose on the deployed stack exactly as the stack deploys do: the project name, the release
// the current link points to as project directory, its compose files, the lock file, stack.env_files and
// stack.profiles. It is for people and for deploy commands (pre_switch_commands, leader_commands, ...), so they
// need not repeat those flags. It takes no deploy lock: deploy commands run while the deploy holds it.

// execCompose replaces the process with docker compose; tests replace it.
var execCompose = syscall.Exec

func runCompose(args []string) int {
	fs := flag.NewFlagSet("compose", flag.ContinueOnError)
	configPath := fs.String("config", "/etc/magenx-deputy-go/config.yaml", "Path to config YAML file")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "Usage: magenx-deputy-go compose [flags] [--] <docker compose command and arguments>\n\n"+
			"Runs docker compose on the deployed stack (stack.dir/current) with the project name, compose files,\n"+
			"lock file, env files and profiles of the stack deploys. Put -- before arguments that start with -.\n"+
			"Example: magenx-deputy-go compose run --rm magento cache:flush\n\n")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return 2
	}
	cfg, err := loadConfig(*configPath)
	if err != nil {
		log.Printf("compose: failed to load config: %v", err)
		return 1
	}
	argv, err := composeCommand(cfg.Stack, fs.Args())
	if err != nil {
		log.Printf("compose: %v", err)
		return 1
	}
	bin, err := exec.LookPath(cfg.Stack.DockerBinary)
	if err != nil {
		log.Printf("compose: %v", err)
		return 1
	}
	// exec, not a child: the terminal, signals and the exit code are those of docker compose
	err = execCompose(bin, append([]string{bin}, argv...), os.Environ())
	log.Printf("compose: exec %s: %v", bin, err)
	return 1
}

// composeCommand returns the docker arguments that run args on the release stack.dir/current points to.
func composeCommand(cfg StackConfig, args []string) ([]string, error) {
	if !cfg.Enabled {
		return nil, errors.New("stack.enabled is false: there is no deployed stack")
	}
	d := &StackDeployer{cfg: cfg}
	dir, _ := d.currentRelease()
	if dir == "" {
		return nil, fmt.Errorf("no stack deployed: %s is missing", d.currentLink())
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s points to %s, which is not a directory", d.currentLink(), dir)
	}
	return d.composeArgs(dir, args...), nil
}
