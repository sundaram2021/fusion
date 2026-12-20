// Package examples embeds the same shop manifests used in the quick start.
package examples

import _ "embed"

//go:embed shop.yaml
var Shop []byte

//go:embed shop-v2.yaml
var ShopV2 []byte

//go:embed shop-v3.yaml
var ShopV3 []byte
