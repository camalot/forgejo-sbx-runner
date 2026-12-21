package doctor

import (
	"context"
	"fmt"
	"regexp"
	"strings"
)

// LogonRight is a Windows logon right a Scheduled Task or a service needs.
type LogonRight struct {
	Display  string // as shown in secpol.msc
	Grant    string // privilege constant in the exported policy
	Deny     string // the matching "Deny log on" constant
	DenyName string // as shown in secpol.msc
	Symptoms string // what a missing right looks like
}

var (
	// BatchLogon is what a Scheduled Task that runs with a stored password needs.
	BatchLogon = LogonRight{
		Display:  "Log on as a batch job",
		Grant:    "SeBatchLogonRight",
		Deny:     "SeDenyBatchLogonRight",
		DenyName: "Deny log on as a batch job",
		Symptoms: "the task fails with 0x8007052E or 0x80070569 (see `schedule status`)",
	}
	// ServiceLogon is what a Windows service running as a named account needs.
	ServiceLogon = LogonRight{
		Display:  "Log on as a service",
		Grant:    "SeServiceLogonRight",
		Deny:     "SeDenyServiceLogonRight",
		DenyName: "Deny log on as a service",
		Symptoms: "the service does not start (error 1069, a logon failure)",
	}
)

var sidPattern = regexp.MustCompile(`^S-1-[0-9]+(-[0-9]+)+$`)

// Groups every token carries, so a right granted to them applies to any account.
// (Everyone, Authenticated Users.)
var universalSIDs = []string{"S-1-1-0", "S-1-5-11"}

// rightsScript exports the effective user-rights policy and lists the local
// groups the account is a direct member of. secedit needs an elevated prompt.
// The account SID is validated before it is placed in the script.
func rightsScript(sid string) string {
	return `$sid = '` + sid + `'
$f = Join-Path ([System.IO.Path]::GetTempPath()) ('sbx-secedit-' + [guid]::NewGuid().ToString('N') + '.inf')
try {
  & secedit.exe /export /cfg $f /areas USER_RIGHTS | Out-Null
  if ($LASTEXITCODE -ne 0 -or -not (Test-Path -LiteralPath $f)) { throw 'secedit /export failed (it needs an elevated prompt)' }
  Get-Content -LiteralPath $f | Where-Object { $_ -match '^Se(Deny)?(Batch|Service)LogonRight\s*=' }
  foreach ($g in Get-LocalGroup -ErrorAction SilentlyContinue) {
    try { if (Get-LocalGroupMember -Group $g -ErrorAction Stop | Where-Object { $_.SID.Value -eq $sid }) { 'GROUP ' + $g.SID.Value } } catch { }
  }
} finally { Remove-Item -LiteralPath $f -Force -ErrorAction SilentlyContinue }`
}

// rightsReport is the parsed output of rightsScript.
type rightsReport struct {
	holders map[string][]string // privilege constant -> SIDs or names, lower-cased, without the leading *
	groups  []string            // SIDs of local groups the account belongs to, lower-cased
}

func parseRights(out string) rightsReport {
	r := rightsReport{holders: map[string][]string{}}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "GROUP "):
			r.groups = append(r.groups, strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "GROUP "))))
		case strings.HasPrefix(line, "Se"):
			name, list, ok := strings.Cut(line, "=")
			if !ok {
				continue
			}
			name = strings.TrimSpace(name)
			for _, h := range strings.Split(list, ",") {
				if h = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(h), "*")); h != "" {
					r.holders[name] = append(r.holders[name], h)
				}
			}
		}
	}
	return r
}

// holder reports who, among the holders of a privilege, covers the account: its
// own SID or name, a local group it is in, or a group every token carries.
func (r rightsReport) holder(priv, sid, user string) (string, bool) {
	name := strings.ToLower(user)
	if _, n, ok := strings.Cut(name, `\`); ok {
		name = n
	}
	member := map[string]bool{strings.ToLower(sid): true}
	for _, g := range r.groups {
		member[g] = true
	}
	for _, u := range universalSIDs {
		member[strings.ToLower(u)] = true
	}
	for _, h := range r.holders[priv] {
		if member[h] {
			return h, true
		}
		if !strings.HasPrefix(h, "s-1-") {
			if _, n, ok := strings.Cut(h, `\`); ok {
				h = n
			}
			if h == name {
				return h, true
			}
		}
	}
	return "", false
}

// LogonRightCheck warns when user does not appear to hold right. It never
// fails: the policy may be set where this check cannot see it (a domain account
// in a domain group, say), and a wrong FAIL would block a working setup. A real
// problem still shows up at start-up as a logon failure, which the warning
// says how to recognise and fix.
func LogonRightCheck(e Env, user string, sid func(account string) (string, error), right LogonRight) Check {
	return Check{Name: "logon-right", Run: func(ctx context.Context) (Status, string) {
		s, err := sid(user)
		if err != nil {
			return Warn, "not checked: the account was not found"
		}
		if !sidPattern.MatchString(s) {
			return Warn, fmt.Sprintf("not checked: %q is not a SID", s)
		}
		out, err := e.ps(ctx, rightsScript(s))
		if err != nil {
			return Warn, fmt.Sprintf("could not read the user rights policy (%v); not checked. "+
				"If %s fails to start, grant %s to %s: secpol.msc > Local Policies > User Rights Assignment > %q",
				err, right.Symptoms, right.Display, user, right.Display)
		}
		rep := parseRights(out)
		if h, denied := rep.holder(right.Deny, s, user); denied {
			return Warn, fmt.Sprintf("%s is denied %q (through %s), and a deny overrides any grant, so %s. "+
				"Remove it: secpol.msc > Local Policies > User Rights Assignment > %q (or the Group Policy that sets it)",
				user, right.Display, h, right.Symptoms, right.DenyName)
		}
		if h, ok := rep.holder(right.Grant, s, user); ok {
			return OK, fmt.Sprintf("%s holds %q (through %s)", user, right.Display, h)
		}
		return Warn, fmt.Sprintf("no grant of %q was found for %s, so %s. Only local group membership is checked, so a grant through a "+
			"domain group is not seen. Grant it: secpol.msc > Local Policies > User Rights Assignment > %q > Add User or Group "+
			"(or the Group Policy that sets it), then register again",
			right.Display, user, right.Symptoms, right.Display)
	}}
}
