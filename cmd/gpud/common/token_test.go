package common

import (
	"flag"
	"os"
	"testing"

	"github.com/urfave/cli"
)

func TestConsumeEnrollmentTokenPrecedence(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want string
	}{
		{name: "environment when flag unset", want: "environment-token"},
		{name: "nonempty flag overrides environment", args: []string{"--token=flag-token"}, want: "flag-token"},
		{name: "empty flag overrides environment", args: []string{"--token="}, want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("GPUD_TOKEN", "environment-token")
			set := flag.NewFlagSet(tt.name, flag.ContinueOnError)
			cli.StringFlag{Name: "token"}.Apply(set)
			if err := set.Parse(tt.args); err != nil {
				t.Fatalf("parse flags: %v", err)
			}

			got, err := ConsumeEnrollmentToken(cli.NewContext(nil, set, nil))
			if err != nil {
				t.Fatalf("ConsumeEnrollmentToken: %v", err)
			}
			if got != tt.want {
				t.Errorf("ConsumeEnrollmentToken = %q, want %q", got, tt.want)
			}
			if value, ok := os.LookupEnv("GPUD_TOKEN"); ok {
				t.Errorf("GPUD_TOKEN remains set to %q", value)
			}
		})
	}
}
