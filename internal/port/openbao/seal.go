package openbao

import "errors"

const (
	// SealType* constants are OpenBao seal type wire values.
	SealTypeAWSKMS        = "awskms"
	SealTypeAzureKeyVault = "azurekeyvault"
	SealTypeGCPCKMS       = "gcpckms"
	SealTypeKMIP          = "kmip"
	SealTypeKMSPlugin     = "kms"
	SealTypeOCIKMS        = "ocikms"
	SealTypePKCS11        = "pkcs11"
	SealTypeStatic        = "static"
	SealTypeTransit       = "transit"
)

// ErrStaticUnsealSourceUnverified indicates that the operator cannot confirm which
// Secret holds the original static unseal key. A different key cannot unseal
// existing data, so callers must wait instead of publishing a workload.
var ErrStaticUnsealSourceUnverified = errors.New("static unseal source is not verified")
