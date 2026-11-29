//go:build herdrcorebundle

package herdrcore

import _ "embed"

// Replaced by scripts/stage-herdr-core.sh via Go -overlay, never committed as a binary.
//
//go:embed seed.payload
var bundledSeedTarGz []byte

const hasBundledSeed = true
