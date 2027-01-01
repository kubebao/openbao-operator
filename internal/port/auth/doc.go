// Package auth defines how the controller and operation Jobs choose
// credentials for OpenBao.
//
// [ControllerJWTAudience] binds a controller token to a target cluster.
// [OperatorJWTAudience] selects the installation audience for projected
// Job tokens. [EffectiveBackupAuth] chooses the configured or bootstrapped
// JWT role before falling back to a token Secret.
//
// [OIDCConfig] carries the issuer and discovery results used to configure
// JWT authentication during self-initialization.
package auth
