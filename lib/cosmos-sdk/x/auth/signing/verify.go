package signing

import (
	"fmt"

	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types/multisig"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
)

// VerifySignature verifies a transaction signature contained in SignatureData abstracting over different signing modes
// and single vs multi-signatures.
func VerifySignature(pubKey cryptotypes.PubKey, signerData SignerData, sigData signing.SignatureData, handler SignModeHandler, tx sdk.Tx) error {
	return VerifySignatureWithVerifier(pubKey, signerData, sigData, handler, tx, nil)
}

// VerifySignatureWithVerifier uses a custom verifier for each signed key.
// A nil verifier keeps the default signature verification behavior.
func VerifySignatureWithVerifier(pubKey cryptotypes.PubKey, signerData SignerData, sigData signing.SignatureData, handler SignModeHandler, tx sdk.Tx, verify cryptotypes.SignatureVerifier) error {
	switch data := sigData.(type) {
	case *signing.SingleSignatureData:
		signBytes, err := handler.GetSignBytes(data.SignMode, signerData, tx)
		if err != nil {
			return err
		}
		if verify == nil {
			verify = cryptotypes.PubKey.VerifySignature
		}
		if !verify(pubKey, signBytes, data.Signature) {
			return fmt.Errorf("unable to verify single signer signature")
		}
		return nil

	case *signing.MultiSignatureData:
		multiPK, ok := pubKey.(multisig.PubKey)
		if !ok {
			return fmt.Errorf("expected %T, got %T", (multisig.PubKey)(nil), pubKey)
		}
		return multisig.VerifyWithVerifier(multiPK, func(mode signing.SignMode) ([]byte, error) {
			return handler.GetSignBytes(mode, signerData, tx)
		}, data, verify)
	default:
		return fmt.Errorf("unexpected SignatureData %T", sigData)
	}
}
