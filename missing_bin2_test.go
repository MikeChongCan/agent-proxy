package main

import (
	"errors"
	"testing"
)

const (
	cmdWording = "'fleet-central' is not recognized as an internal or external command,\r\noperable program or batch file.\r\n"
	psWording  = "fleet-central : The term 'fleet-central' is not recognized as the name of a cmdlet, function, script file, or operable program.\r\n"
)

// Round 2, S9: fish is a launch failure with exit 127; the Windows wordings
// need their own exit code and an empty stdout; the name must be the binary.
func TestMissingBinaryFishAndWindowsWordings(t *testing.T) {
	setHome(t)
	saveMachines([]Machine{{Name: "pika", SSH: "pika"}, {Name: "win", SSH: "win", OS: "windows"}})
	for _, tc := range []struct {
		name    string
		host    string
		r       sshReply
		missing bool
	}{
		{"fish", "pika", sshReply{err: "fish: Unknown command: fleet-central\n", code: 127}, true},
		{"fish other binary", "pika", sshReply{err: "fish: Unknown command: claude\n", code: 127}, false},
		{"fish wording, exit 1", "pika", sshReply{err: "fish: Unknown command: fleet-central\n", code: 1}, false},
		{"fish, stdout does not matter for 127", "pika", sshReply{out: "x\n", err: "fish: Unknown command: fleet-central\n", code: 127}, true}, // 127 is the shell's own code
		{"cmd 9009", "win", sshReply{err: cmdWording, code: 9009}, true},
		{"cmd 9009 as ssh shows it", "win", sshReply{err: cmdWording, code: 49}, true},
		{"cmd seen on OpenSSH for Windows", "win", sshReply{err: cmdWording, code: 1}, true},
		{"cmd wording, other exit", "win", sshReply{err: cmdWording, code: 2}, false},
		{"cmd wording, stdout", "win", sshReply{out: "partial\n", err: cmdWording, code: 9009}, false},
		{"cmd wording, other binary", "win", sshReply{err: "'claude' is not recognized as an internal or external command,\r\n", code: 9009}, false},
		{"ps", "win", sshReply{err: psWording, code: 1}, true},
		{"ps, exit 2", "win", sshReply{err: psWording, code: 2}, false},
		{"ps, exit 9009", "win", sshReply{err: psWording, code: 9009}, false},
		{"ps, stdout", "win", sshReply{out: "x", err: psWording, code: 1}, false},
		{"ps, other binary", "win", sshReply{err: "claude : The term 'claude' is not recognized as the name of a cmdlet, function, script file, or operable program.\r\n", code: 1}, false},
	} {
		fakeSSH(t, func(sshCall) sshReply { return tc.r })
		capture(t)
		err := runOn(tc.host, "ls", nil)
		var mb *missingBinErr
		if got := errors.As(err, &mb); got != tc.missing {
			t.Errorf("%s: missing = %v, want %v (err %v)", tc.name, got, tc.missing, err)
		}
	}
}
