package cli

import (
	"fmt"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authcli "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/client/cli"
)

// BlockWaiter is implemented by both the SDK fixture and the localnet CLI.
type BlockWaiter interface {
	WaitForNextBlock() error
}

// CheckTxCode verifies the delivered transaction's result code.
func CheckTxCode(network BlockWaiter, clientCtx client.Context, txHash string, expectedCode uint32) error {
	response, err := GetTxResponse(network, clientCtx, txHash)
	if err != nil {
		return err
	}
	if response.Code != expectedCode {
		return fmt.Errorf("expected code %d, got %d", expectedCode, response.Code)
	}
	return nil
}

// GetTxResponse checks for an indexed transaction before waiting up to two blocks.
func GetTxResponse(network BlockWaiter, clientCtx client.Context, txHash string) (sdk.TxResponse, error) {
	for attempt := 0; ; attempt++ {
		out, err := ExecTestCLICmd(clientCtx, authcli.QueryTxCmd(), []string{txHash, fmt.Sprintf("--%s=json", flags.FlagOutput)})
		if err == nil {
			var response sdk.TxResponse
			if err := clientCtx.Codec.UnmarshalJSON(out.Bytes(), &response); err != nil {
				return sdk.TxResponse{}, err
			}
			return response, nil
		}
		if attempt == 2 {
			return sdk.TxResponse{}, err
		}
		if err := network.WaitForNextBlock(); err != nil {
			return sdk.TxResponse{}, fmt.Errorf("failed to wait for next block: %w", err)
		}
	}
}
