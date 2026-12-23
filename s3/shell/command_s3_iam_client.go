package shell

import (
	"hanzo.ai/s3/s3/pb"
	iamwire "hanzo.ai/s3/s3/wire/iam"
)

// withIamClient invokes fn against the filer's IAM service over the Pure-PQ
// mTLS 1.3 ZAP transport. The IAM service listens on its own ZAP endpoint at
// FilerAddress.ToIamZapAddress() (grpcPort+10000), separate from the shared
// gRPC port. Connection-level security is provided by the Pure-PQ ZAP
// transport, so the shell no longer mints an admin Bearer token per call.
func (ce *CommandEnv) withIamClient(fn func(client *iamwire.HanzoIdentityAccessManagementClient) error) error {
	conn, err := pb.DialZap(ce.option.FilerAddress.ToIamZapAddress(), "grpc.client")
	if err != nil {
		return err
	}
	defer conn.Close()
	return fn(iamwire.NewHanzoIdentityAccessManagementClient(conn, nil))
}
