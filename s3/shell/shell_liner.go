package shell

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path"
	"slices"
	"strings"

	"hanzo.ai/s3/s3/cluster"
	"hanzo.ai/s3/s3/pb"
	"hanzo.ai/s3/s3/pb/master_pb"
	"hanzo.ai/s3/s3/util"
	"hanzo.ai/s3/s3/util/grace"

	"github.com/peterh/liner"
	"golang.org/x/term"
	flag "hanzo.ai/s3/s3/util/fla9"
)

var historyPath = path.Join(os.TempDir(), "s3-shell")

func RunShell(options ShellOptions) {
	_ = RunShellWithError(options)
}

func RunShellWithError(options ShellOptions) error {
	slices.SortFunc(Commands, func(a, b command) int {
		return strings.Compare(a.Name(), b.Name())
	})

	if !options.Debug {
		flag.Set("alsologtostderr", "false")
		flag.Set("logtostderr", "false")
	}

	interactive := options.Command == "" && liner.TerminalSupported() && term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd()))

	var line *liner.State
	if interactive {
		line = liner.NewLiner()
		defer line.Close()
		grace.OnInterrupt(func() {
			line.Close()
		})

		line.SetCtrlCAborts(true)
		line.SetTabCompletionStyle(liner.TabPrints)

		setCompletionHandler(line)
		loadHistory(line)

		defer saveHistory(line)
	}

	commandEnv := NewCommandEnv(&options)

	ctx := context.Background()
	go commandEnv.MasterClient.KeepConnectedToMaster(ctx)
	commandEnv.MasterClient.WaitUntilConnected(ctx)

	if commandEnv.option.FilerAddress == "" {
		var filers []pb.ServerAddress
		commandEnv.MasterClient.WithClient(false, func(client master_pb.HanzoClient) error {
			resp, err := client.ListClusterNodes(context.Background(), &master_pb.ListClusterNodesRequest{
				ClientType: cluster.FilerType,
				FilerGroup: *options.FilerGroup,
			})
			if err != nil {
				return err
			}

			for _, clusterNode := range resp.ClusterNodes {
				filers = append(filers, pb.ServerAddress(clusterNode.Address))
			}
			return nil
		})
		if len(filers) > 0 {
			commandEnv.option.FilerAddress = filers[rand.IntN(len(filers))]
		}
		if options.Debug {
			if len(filers) > 0 {
				fmt.Fprintf(os.Stderr, "master: %s filers: %v\n", *options.Masters, filers)
			} else {
				fmt.Fprintf(os.Stderr, "master: %s\n", *options.Masters)
			}
		}
	}

	if options.Command != "" {
		return runScript(options.Command, commandEnv)
	}

	if interactive {
		for {
			cmd, err := line.Prompt("> ")
			if err != nil {
				if err != io.EOF {
					fmt.Fprintf(os.Stderr, "%v\n", err)
				}
				return nil
			}

			if strings.TrimSpace(cmd) != "" {
				line.AppendHistory(cmd)
			}

			for _, c := range util.StringSplit(cmd, ";") {
				if processEachCmd(c, commandEnv) {
					return nil
				}
			}
		}
	} else {
		scanner := bufio.NewScanner(os.Stdin)
		for scanner.Scan() {
			cmd := scanner.Text()
			for _, c := range util.StringSplit(cmd, ";") {
				if processEachCmd(c, commandEnv) {
					return nil
				}
			}
		}
		if err := scanner.Err(); err != nil {
			fmt.Fprintf(os.Stderr, "error reading stdin: %v\n", err)
			return err
		}
	}
	return nil
}

func runScript(script string, commandEnv *CommandEnv) error {
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		for _, c := range util.StringSplit(trimmed, ";") {
			exit, err := processEachCmdErr(c, commandEnv)
			if err != nil {
				return err
			}
			if exit {
				return nil
			}
		}
	}
	return nil
}

func processEachCmd(cmd string, commandEnv *CommandEnv) bool {
	exit, _ := processEachCmdErr(cmd, commandEnv)
	return exit
}

func processEachCmdErr(cmd string, commandEnv *CommandEnv) (bool, error) {
	cmds := splitCommandLine(cmd)

	if len(cmds) == 0 {
		return false, nil
	}

	args := cmds[1:]
	name := cmds[0]
	if name == "help" || name == "?" {
		printHelp(cmds)
		return false, nil
	}
	if name == "exit" || name == "quit" {
		return true, nil
	}

	foundCommand := false
	for _, c := range Commands {
		if c.Name() == name || c.Name() == "fs."+name {
			foundCommand = true
			if err := c.Do(args, commandEnv, os.Stdout); err != nil {
				fmt.Fprintf(os.Stderr, "error: %v\n", err)
				return false, err
			}
		}
	}
	if !foundCommand {
		err := fmt.Errorf("unknown command: %v", name)
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return false, err
	}
	return false, nil
}

func splitCommandLine(line string) []string {
	tokens, _ := parseShellInput(line, true)
	return tokens
}

func parseShellInput(line string, split bool) (args []string, unbalanced bool) {
	var current strings.Builder
	inDoubleQuotes := false
	inSingleQuotes := false
	escaped := false

	for i := 0; i < len(line); i++ {
		c := line[i]

		if escaped {
			current.WriteByte(c)
			escaped = false
			continue
		}

		if c == '\\' && !inSingleQuotes {
			escaped = true
			continue
		}

		if c == '"' && !inSingleQuotes {
			inDoubleQuotes = !inDoubleQuotes
			continue
		}

		if c == '\'' && !inDoubleQuotes {
			inSingleQuotes = !inSingleQuotes
			continue
		}

		if split && (c == ' ' || c == '\t' || c == '\n' || c == '\r') && !inDoubleQuotes && !inSingleQuotes {
			if current.Len() > 0 {
				args = append(args, current.String())
				current.Reset()
			}
			continue
		}

		current.WriteByte(c)
	}

	if current.Len() > 0 {
		args = append(args, current.String())
	}

	return args, inDoubleQuotes || inSingleQuotes || escaped
}

func printGenericHelp() {
	msg :=
		`Type:	"help <command>" for help on <command>. Most commands support "<command> -h" also for options. 
`
	fmt.Print(msg)

	for _, c := range Commands {
		if c.HasTag(Hidden) {
			continue
		}
		helpTexts := strings.SplitN(c.Help(), "\n", 2)
		fmt.Printf("  %-30s\t# %s \n", c.Name(), helpTexts[0])
	}
}

func printHelp(cmds []string) {
	args := cmds[1:]
	if len(args) == 0 {
		printGenericHelp()
	} else if len(args) > 1 {
		fmt.Println()
	} else {
		cmd := strings.ToLower(args[0])

		for _, c := range Commands {
			if strings.ToLower(c.Name()) == cmd {
				fmt.Printf("  %s\t# %s\n", c.Name(), c.Help())
				fmt.Printf("use \"%s -h\" for more details\n", c.Name())
			}
		}
	}
}

func setCompletionHandler(line *liner.State) {
	line.SetCompleter(func(line string) (c []string) {
		for _, i := range Commands {
			if strings.HasPrefix(i.Name(), strings.ToLower(line)) {
				c = append(c, i.Name())
			}
		}
		return
	})
}

func loadHistory(line *liner.State) {
	if f, err := os.Open(historyPath); err == nil {
		line.ReadHistory(f)
		f.Close()
	}
}

func saveHistory(line *liner.State) {
	if f, err := os.Create(historyPath); err != nil {
		fmt.Fprintf(os.Stderr, "Error creating history file: %v\n", err)
	} else {
		if _, err = line.WriteHistory(f); err != nil {
			fmt.Fprintf(os.Stderr, "Error writing history file: %v\n", err)
		}
		f.Close()
	}
}
