package command

import (
	"fmt"
	"os"

	"hanzo.ai/s3/s3/pb"

	"hanzo.ai/s3/s3/security"
	"hanzo.ai/s3/s3/shell"
	"hanzo.ai/s3/s3/util"
)

var (
	shellOptions      shell.ShellOptions
	shellInitialFiler *string
	shellCluster      *string
	shellDebug        *bool
	shellCommand      *string
)

func init() {
	cmdShell.Run = runShell // break init cycle
	shellOptions.Masters = cmdShell.Flag.String("master", "", "comma-separated master servers, e.g. localhost:9333")
	shellOptions.FilerGroup = cmdShell.Flag.String("filerGroup", "", "filerGroup for the filers")
	shellInitialFiler = cmdShell.Flag.String("filer", "", "filer host and port for initial connection, e.g. localhost:8888")
	shellCluster = cmdShell.Flag.String("cluster", "", "cluster defined in shell.toml")
	shellDebug = cmdShell.Flag.Bool("debug", false, "print informational logs to stderr")
	shellCommand = cmdShell.Flag.String("c", "", "non-interactive command(s) separated by ';' or newline; exits non-zero on error")
}

var cmdShell = &Command{
	UsageLine: "shell",
	Short:     "run interactive administrative commands",
	Long: `run interactive administrative commands.

	Generate shell.toml via "s3 scaffold -config=shell"

`,
}

func runShell(command *Command, args []string) bool {

	util.LoadSecurityConfiguration()
	shellOptions.GrpcDialOption = security.LoadClientTLS(util.GetViper(), "grpc.client")
	shellOptions.Directory = "/"

	util.LoadConfiguration("shell", false)
	viper := util.GetViper()
	cluster := viper.GetString("cluster.default")
	if *shellCluster != "" {
		cluster = *shellCluster
	}

	if *shellOptions.Masters == "" {
		if cluster == "" {
			*shellOptions.Masters = "localhost:9333"
		} else {
			*shellOptions.Masters = viper.GetString("cluster." + cluster + ".master")
		}
	}

	filerAddress := *shellInitialFiler
	if filerAddress == "" && cluster != "" {
		filerAddress = viper.GetString("cluster." + cluster + ".filer")
	}
	shellOptions.FilerAddress = pb.ServerAddress(filerAddress)
	shellOptions.Debug = *shellDebug
	shellOptions.Command = *shellCommand
	if shellOptions.Debug {
		fmt.Fprintf(os.Stderr, "master: %s filer: %s\n", *shellOptions.Masters, shellOptions.FilerAddress)
	}

	if err := shell.RunShellWithError(shellOptions); err != nil {
		return false
	}

	return true

}
