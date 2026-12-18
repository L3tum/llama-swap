package cmdutil

import (
	"slices"
	"testing"
)

func TestCmdUtil_SplitCommand(t *testing.T) {
	cases := []struct {
		name    string
		cmd     string
		want    []string
		wantErr bool
	}{
		{
			name: "simple",
			cmd:  "docker run --name m1 image",
			want: []string{"docker", "run", "--name", "m1", "image"},
		},
		{
			name: "backslash continuation",
			cmd:  "docker run --name m1 \\\n  image",
			want: []string{"docker", "run", "--name", "m1", "image"},
		},
		{
			name: "comment lines dropped",
			cmd:  "# comment\ndocker run image",
			want: []string{"docker", "run", "image"},
		},
		{
			name: "quoting",
			cmd:  `cmd --flag "quoted value" single`,
			want: []string{"cmd", "--flag", "quoted value", "single"},
		},
		{
			name:    "empty",
			cmd:     "",
			wantErr: true,
		},
		{
			name:    "comments only",
			cmd:     "# just a comment",
			wantErr: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := SplitCommand(tc.cmd)
			if (err != nil) != tc.wantErr {
				t.Fatalf("SplitCommand(%q) error = %v, want error %v", tc.cmd, err, tc.wantErr)
			}
			if err != nil {
				return
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("SplitCommand(%q) = %v, want %v", tc.cmd, got, tc.want)
			}
		})
	}
}
