package aws

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

func TestCheckRequiredPermissions(t *testing.T) {
	for name, tc := range map[string]struct {
		denied  string
		wantErr string
	}{
		"all allowed": {},
		"one denied":  {denied: "eks:DescribeCluster", wantErr: "missing permissions: eks:DescribeCluster"},
	} {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.Form.Get("ActionNames.member.1") == "s3:PutObject" {
					want := "arn:aws:s3:::unitune-buildctx-111111111111-us-east-1/contexts/*"
					if got := r.Form.Get("ResourceArns.member.1"); got != want {
						t.Errorf("upload checked against %q, want %q", got, want)
					}
				}
				fmt.Fprint(w, `<SimulatePrincipalPolicyResponse><SimulatePrincipalPolicyResult><EvaluationResults>`)
				for i := 1; r.Form.Has(fmt.Sprintf("ActionNames.member.%d", i)); i++ {
					action := r.Form.Get(fmt.Sprintf("ActionNames.member.%d", i))
					decision := "allowed"
					if action == tc.denied {
						decision = "implicitDeny"
					}
					fmt.Fprintf(w, `<member><EvalActionName>%s</EvalActionName><EvalDecision>%s</EvalDecision></member>`, action, decision)
				}
				fmt.Fprint(w, `</EvaluationResults></SimulatePrincipalPolicyResult></SimulatePrincipalPolicyResponse>`)
			}))
			defer server.Close()

			err := CheckRequiredPermissions(aws.Config{
				Region:       "us-east-1",
				BaseEndpoint: aws.String(server.URL),
				Credentials:  aws.AnonymousCredentials{},
			}, "arn:aws:iam::111111111111:user/test")

			got := ""
			if err != nil {
				got = err.Error()
			}
			if got != tc.wantErr {
				t.Errorf("got error %q, want %q", got, tc.wantErr)
			}
		})
	}
}

func TestGetPolicySourceArnKeepsRolePath(t *testing.T) {
	const roleArn = "arn:aws:iam::111111111111:role/aws-reserved/sso.amazonaws.com/AWSReservedSSO_Admin_1"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		switch r.Form.Get("Action") {
		case "GetCallerIdentity":
			fmt.Fprint(w, `<GetCallerIdentityResponse><GetCallerIdentityResult><Arn>arn:aws:sts::111111111111:assumed-role/AWSReservedSSO_Admin_1/me</Arn></GetCallerIdentityResult></GetCallerIdentityResponse>`)
		case "GetRole":
			if name := r.Form.Get("RoleName"); name != "AWSReservedSSO_Admin_1" {
				t.Errorf("looked up role %q", name)
			}
			fmt.Fprintf(w, `<GetRoleResponse><GetRoleResult><Role><Arn>%s</Arn></Role></GetRoleResult></GetRoleResponse>`, roleArn)
		}
	}))
	defer server.Close()

	got, err := GetPolicySourceArn(aws.Config{
		Region:       "us-east-1",
		BaseEndpoint: aws.String(server.URL),
		Credentials:  aws.AnonymousCredentials{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got != roleArn {
		t.Errorf("got %q, want %q", got, roleArn)
	}
}
