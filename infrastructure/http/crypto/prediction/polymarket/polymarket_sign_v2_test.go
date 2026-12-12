package polymarket

import (
	"context"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/gph-tech/fgmm-strategy-bitfinex/domain/http/entity"
)

func TestPolymarketExchangeDomainMatchesSourceContract(t *testing.T) {
	if eip712DomainVersion != "2" || ctfExchangeAddress != "0xE111180000d2663C0091e4f400237545B87B996B" || negRiskCTFExchangeAddress != "0xe2222d279d744050d28e00520010520000310F59" {
		t.Fatalf("EIP-712 domain mismatch: version=%q ctf=%q negRisk=%q", eip712DomainVersion, ctfExchangeAddress, negRiskCTFExchangeAddress)
	}
}

const (
	testFunder  = "0x1234567890123456789012345678901234567890"
	testTokenID = "71321045679252212594626385532706912750332728571942532289631379312455583992585"
)

func newTestPolymarket() *Polymarket {
	// digest 推导 / 字段校验流程不依赖 client / baseURL，零值结构体即可。
	return &Polymarket{}
}

func limitBuyOrderData() map[string]interface{} {
	return map[string]interface{}{
		"side":       "BUY",
		"price":      "0.5",
		"size":       "100",
		"amount":     "",
		"token_id":   testTokenID,
		"order_type": "GTC",
	}
}

// poly1271TestOrder 构造一个字段类型与 signOrderPoly1271 产出一致的待签 order（maker==signer==funder）。
func poly1271TestOrder() map[string]interface{} {
	tokenID, _ := new(big.Int).SetString(testTokenID, 10)
	return map[string]interface{}{
		"salt":          big.NewInt(123456789),
		"maker":         strings.ToLower(testFunder),
		"signer":        strings.ToLower(testFunder),
		"tokenId":       tokenID,
		"makerAmount":   big.NewInt(2000000),
		"takerAmount":   big.NewInt(1980000),
		"side":          0,
		"signatureType": sigType1271,
		"timestamp":     big.NewInt(1781767975002),
		"metadata":      zeroBytes32,
		"builder":       zeroBytes32,
	}
}

// TestPoly1271TypeStringsMatchOfficial 验证三个 EIP-712 类型字符串与官方 py-clob-client-v2 字节级一致。
// 任何 typo 都会让链上 1271 验签直接失败。
func TestPoly1271TypeStringsMatchOfficial(t *testing.T) {
	wantOrder := "Order(uint256 salt,address maker,address signer,uint256 tokenId," +
		"uint256 makerAmount,uint256 takerAmount,uint8 side,uint8 signatureType," +
		"uint256 timestamp,bytes32 metadata,bytes32 builder)"
	wantSolady := "TypedDataSign(Order contents,string name,string version,uint256 chainId," +
		"address verifyingContract,bytes32 salt)" + wantOrder
	wantDomain := "EIP712Domain(string name,string version,uint256 chainId,address verifyingContract)"

	if orderTypeStringV2 != wantOrder {
		t.Errorf("orderTypeStringV2 mismatch\n  got:  %q\n  want: %q", orderTypeStringV2, wantOrder)
	}
	if soladyTypeStringV2 != wantSolady {
		t.Errorf("soladyTypeStringV2 mismatch\n  got:  %q\n  want: %q", soladyTypeStringV2, wantSolady)
	}
	if domainTypeStringV2 != wantDomain {
		t.Errorf("domainTypeStringV2 mismatch\n  got:  %q\n  want: %q", domainTypeStringV2, wantDomain)
	}
	if depositWalletDomainNameV2 != "DepositWallet" {
		t.Errorf("depositWalletDomainNameV2 = %q, want DepositWallet", depositWalletDomainNameV2)
	}
	if depositWalletDomainVersionV2 != "1" {
		t.Errorf("depositWalletDomainVersionV2 = %q, want 1", depositWalletDomainVersionV2)
	}
}

// TestPoly1271Digest_Derivation 验证 1271 内层待签 digest 的纯推导。
// 逐项独立重算 appDomainSep / tdsHash / digest，与 poly1271Digest 输出做字节级比对。
func TestPoly1271Digest_Derivation(t *testing.T) {
	p := newTestPolymarket()
	for _, negRisk := range []bool{false, true} {
		t.Run(map[bool]string{false: "exchange_v2", true: "neg_risk_exchange_v2"}[negRisk], func(t *testing.T) {
			order := poly1271TestOrder()
			digest, appDomainSep, contentsHash, err := p.poly1271Digest(order, negRisk, "")
			if err != nil {
				t.Fatalf("poly1271Digest: %v", err)
			}
			if len(digest) != 32 || len(appDomainSep) != 32 || len(contentsHash) != 32 {
				t.Fatalf("hash 长度异常: digest=%d appDomainSep=%d contentsHash=%d",
					len(digest), len(appDomainSep), len(contentsHash))
			}

			verifyingContract := ctfExchangeAddress
			if negRisk {
				verifyingContract = negRiskCTFExchangeAddress
			}
			chainIDBytes := common.LeftPadBytes(big.NewInt(int64(eip712ChainID)).Bytes(), 32)

			// appDomainSep 必须用正确的 V2 合约地址算出
			wantAppDomainSep := crypto.Keccak256(
				crypto.Keccak256([]byte(domainTypeStringV2)),
				crypto.Keccak256([]byte(eip712DomainName)),
				crypto.Keccak256([]byte(eip712DomainVersion)),
				chainIDBytes,
				common.LeftPadBytes(common.HexToAddress(verifyingContract).Bytes(), 32),
			)
			if !bytesEqual(appDomainSep, wantAppDomainSep) {
				t.Errorf("appDomainSep mismatch\n  got:  %x\n  want: %x", appDomainSep, wantAppDomainSep)
			}

			// 用返回的 contentsHash 重算 tdsHash + digest，验证 digest 组装正确（signer == funder）
			signerBytes := common.LeftPadBytes(common.HexToAddress(testFunder).Bytes(), 32)
			tdsHash := crypto.Keccak256(
				crypto.Keccak256([]byte(soladyTypeStringV2)),
				contentsHash,
				crypto.Keccak256([]byte(depositWalletDomainNameV2)),
				crypto.Keccak256([]byte(depositWalletDomainVersionV2)),
				chainIDBytes,
				signerBytes,
				make([]byte, 32),
			)
			wantDigest := crypto.Keccak256([]byte{0x19, 0x01}, appDomainSep, tdsHash)
			if !bytesEqual(digest, wantDigest) {
				t.Errorf("digest mismatch\n  got:  %x\n  want: %x", digest, wantDigest)
			}
		})
	}
}

// TestPoly1271_RejectsMissingProxy POLY_1271 必须在 ProxyAddress 里给 deposit wallet 地址。
func TestPoly1271_RejectsMissingProxy(t *testing.T) {
	p := newTestPolymarket()
	account := entity.PolymarketAccount{
		SignatureType: sigType1271,
		// ProxyAddress 留空
	}
	_, _, err := p.signOrderPoly1271(context.Background(), limitBuyOrderData(), account, false, "")
	if err == nil {
		t.Fatal("expected error for missing ProxyAddress, got nil")
	}
	if !strings.Contains(err.Error(), "proxy_address") {
		t.Errorf("err = %v, want it to mention proxy_address", err)
	}
}

// TestPoly1271ClobAuthTypeStrings L1 ClobAuth 包装用的类型字符串形状固定。
func TestPoly1271ClobAuthTypeStrings(t *testing.T) {
	wantClob := "ClobAuth(address address,string timestamp,uint256 nonce,string message)"
	wantDomain := "EIP712Domain(string name,string version,uint256 chainId)"
	wantSolady := "TypedDataSign(ClobAuth contents,string name,string version,uint256 chainId," +
		"address verifyingContract,bytes32 salt)" + wantClob
	if clobAuthTypeString != wantClob {
		t.Errorf("clobAuthTypeString mismatch\n  got:  %q\n  want: %q", clobAuthTypeString, wantClob)
	}
	if l1DomainTypeString != wantDomain {
		t.Errorf("l1DomainTypeString mismatch\n  got:  %q\n  want: %q", l1DomainTypeString, wantDomain)
	}
	if soladyTypeStringClobAuth != wantSolady {
		t.Errorf("soladyTypeStringClobAuth mismatch\n  got:  %q\n  want: %q", soladyTypeStringClobAuth, wantSolady)
	}
}

// TestPoly1271ClobAuthDigest_Derivation 验证 L1 ClobAuth ERC-7739 digest 组装。
func TestPoly1271ClobAuthDigest_Derivation(t *testing.T) {
	p := newTestPolymarket()
	ts := "1700000000"
	nonce := int64(0)
	digest, appDomainSep, contentsHash, err := p.poly1271ClobAuthDigest(testFunder, ts, nonce)
	if err != nil {
		t.Fatalf("poly1271ClobAuthDigest: %v", err)
	}
	if len(digest) != 32 || len(appDomainSep) != 32 || len(contentsHash) != 32 {
		t.Fatalf("hash 长度异常: digest=%d appDomainSep=%d contentsHash=%d",
			len(digest), len(appDomainSep), len(contentsHash))
	}

	chainIDBytes := common.LeftPadBytes(big.NewInt(int64(eip712ChainID)).Bytes(), 32)
	wantAppDomainSep := crypto.Keccak256(
		crypto.Keccak256([]byte(l1DomainTypeString)),
		crypto.Keccak256([]byte("ClobAuthDomain")),
		crypto.Keccak256([]byte(clobAuthDomainVersion)),
		chainIDBytes,
	)
	if !bytesEqual(appDomainSep, wantAppDomainSep) {
		t.Errorf("ClobAuth appDomainSep mismatch\n  got:  %x\n  want: %x", appDomainSep, wantAppDomainSep)
	}

	depositBytes := common.LeftPadBytes(common.HexToAddress(testFunder).Bytes(), 32)
	tdsHash := crypto.Keccak256(
		crypto.Keccak256([]byte(soladyTypeStringClobAuth)),
		contentsHash,
		crypto.Keccak256([]byte(depositWalletDomainNameV2)),
		crypto.Keccak256([]byte(depositWalletDomainVersionV2)),
		chainIDBytes,
		depositBytes,
		make([]byte, 32),
	)
	wantDigest := crypto.Keccak256([]byte{0x19, 0x01}, appDomainSep, tdsHash)
	if !bytesEqual(digest, wantDigest) {
		t.Errorf("ClobAuth digest mismatch\n  got:  %x\n  want: %x", digest, wantDigest)
	}
}

// TestBuildPoly1271ClobAuthSignature_PacksTrailer 签名长度 = 65 + 32 + 32 + typeLen + 2。
func TestBuildPoly1271ClobAuthSignature_PacksTrailer(t *testing.T) {
	// anvil #0 公开测试私钥
	const pk = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	p := newTestPolymarket()
	sig, err := p.buildPoly1271ClobAuthSignature(pk, testFunder, "1700000000", 0)
	if err != nil {
		t.Fatalf("buildPoly1271ClobAuthSignature: %v", err)
	}
	raw := common.FromHex(sig)
	wantLen := 65 + 32 + 32 + len(clobAuthTypeString) + 2
	if len(raw) != wantLen {
		t.Fatalf("wrapped sig len=%d, want %d", len(raw), wantLen)
	}
	typeStart := 65 + 32 + 32
	typeEnd := typeStart + len(clobAuthTypeString)
	if string(raw[typeStart:typeEnd]) != clobAuthTypeString {
		t.Errorf("contents type string mismatch in trailer")
	}
}

// TestPoly1271_ContentsHashMatchesABI eth_abi 方式编码 contentsHash，与手写 encodeValue 路径字节级一致。
func TestPoly1271_ContentsHashMatchesABI(t *testing.T) {
	p := newTestPolymarket()
	order := poly1271TestOrder()
	_, _, contentsHash, err := p.poly1271Digest(order, true, "")
	if err != nil {
		t.Fatalf("poly1271Digest: %v", err)
	}
	want := poly1271ContentsHashABI(t, order)
	if !bytesEqual(contentsHash, want) {
		t.Fatalf("contentsHash mismatch\n  got:  %x\n  want: %x", contentsHash, want)
	}
}

func poly1271ContentsHashABI(t *testing.T, order map[string]interface{}) []byte {
	t.Helper()
	var orderTypeHash [32]byte
	copy(orderTypeHash[:], crypto.Keccak256([]byte(orderTypeStringV2)))
	salt, _ := order["salt"].(*big.Int)
	maker := common.HexToAddress(order["maker"].(string))
	signer := common.HexToAddress(order["signer"].(string))
	tokenID := order["tokenId"].(*big.Int)
	makerAmount := order["makerAmount"].(*big.Int)
	takerAmount := order["takerAmount"].(*big.Int)
	side := uint8(order["side"].(int))
	sigType := uint8(order["signatureType"].(int))
	timestamp := order["timestamp"].(*big.Int)
	meta := common.HexToHash(order["metadata"].(string))
	builder := common.HexToHash(order["builder"].(string))

	uint8Ty, _ := abi.NewType("uint8", "", nil)
	bytes32Ty, _ := abi.NewType("bytes32", "", nil)
	u256Ty, _ := abi.NewType("uint256", "", nil)
	addrTy, _ := abi.NewType("address", "", nil)
	args := abi.Arguments{
		{Type: bytes32Ty}, {Type: u256Ty}, {Type: addrTy}, {Type: addrTy},
		{Type: u256Ty}, {Type: u256Ty}, {Type: u256Ty},
		{Type: uint8Ty}, {Type: uint8Ty}, {Type: u256Ty},
		{Type: bytes32Ty}, {Type: bytes32Ty},
	}
	packed, err := args.Pack(
		orderTypeHash, salt, maker, signer, tokenID, makerAmount, takerAmount,
		side, sigType, timestamp, meta, builder,
	)
	if err != nil {
		t.Fatalf("abi.Pack: %v", err)
	}
	return crypto.Keccak256(packed)
}

// TestPoly1271_EcrecoverFromEnv 在 116 上：POLY_PRIVATE_KEY=... POLY_PROXY=... go test -run EcrecoverFromEnv
func TestPoly1271_EcrecoverFromEnv(t *testing.T) {
	pk := strings.TrimSpace(os.Getenv("POLY_PRIVATE_KEY"))
	proxy := strings.TrimSpace(os.Getenv("POLY_PROXY"))
	if pk == "" || proxy == "" {
		t.Skip("set POLY_PRIVATE_KEY and POLY_PROXY to run")
	}
	key, err := crypto.HexToECDSA(strings.TrimPrefix(pk, "0x"))
	if err != nil {
		t.Fatalf("pk: %v", err)
	}
	eoa := crypto.PubkeyToAddress(key.PublicKey)
	p := newTestPolymarket()
	account := entity.PolymarketAccount{
		SignatureType: sigType1271,
		ProxyAddress:  proxy,
		EOAAddress:    eoa.Hex(),
		PrivateKey:    pk,
	}
	signed, _, err := p.signOrderPoly1271(context.Background(), limitBuyOrderData(), account, true, "v2")
	if err != nil {
		t.Fatalf("signOrderPoly1271: %v", err)
	}
	raw := common.FromHex(signed["signature"].(string))
	if len(raw) < 65 {
		t.Fatalf("sig len %d", len(raw))
	}
	order := poly1271TestOrderFromSigned(t, signed)
	digest, _, _, err := p.poly1271Digest(order, true, "v2")
	if err != nil {
		t.Fatalf("digest: %v", err)
	}
	inner := append([]byte(nil), raw[:65]...)
	if inner[64] >= 27 {
		inner[64] -= 27
	}
	pub, err := crypto.SigToPub(digest, inner)
	if err != nil {
		t.Fatalf("ecrecover: %v", err)
	}
	got := crypto.PubkeyToAddress(*pub)
	if !strings.EqualFold(got.Hex(), eoa.Hex()) {
		t.Fatalf("recovered %s want eoa %s", got.Hex(), eoa.Hex())
	}

	// 若 CLOB 用标准 V2 Order EIP-712（非 POLY_1271 包装 digest）验内层 ECDSA，ecrecover 也会对不上包装 digest。
	stdHash, err := p.hashEIP712(orderEIP712DomainForClobMarket(true, "v2"), orderEIP712DomainTypesWithOrder(), "Order", order)
	if err != nil {
		t.Fatalf("hashEIP712: %v", err)
	}
	pub2, err := crypto.SigToPub(stdHash.Bytes(), inner)
	if err == nil {
		got2 := crypto.PubkeyToAddress(*pub2)
		t.Logf("ecrecover_standard_EIP712_order=%s (match_eoa=%v)", got2.Hex(), strings.EqualFold(got2.Hex(), eoa.Hex()))
	}
}

func orderEIP712DomainTypesWithOrder() map[string][]map[string]string {
	types := orderEIP712DomainTypes()
	types["Order"] = []map[string]string{
		{"name": "salt", "type": "uint256"}, {"name": "maker", "type": "address"},
		{"name": "signer", "type": "address"},
		{"name": "tokenId", "type": "uint256"}, {"name": "makerAmount", "type": "uint256"},
		{"name": "takerAmount", "type": "uint256"}, {"name": "side", "type": "uint8"},
		{"name": "signatureType", "type": "uint8"}, {"name": "timestamp", "type": "uint256"},
		{"name": "metadata", "type": "bytes32"}, {"name": "builder", "type": "bytes32"},
	}
	return types
}

func poly1271TestOrderFromSigned(t *testing.T, signed map[string]interface{}) map[string]interface{} {
	t.Helper()
	tokenID, ok := new(big.Int).SetString(signed["tokenId"].(string), 10)
	if !ok {
		t.Fatalf("tokenId")
	}
	ts, ok := new(big.Int).SetString(signed["timestamp"].(string), 10)
	if !ok {
		t.Fatalf("timestamp")
	}
	makerAmt, ok := new(big.Int).SetString(signed["makerAmount"].(string), 10)
	if !ok {
		t.Fatalf("makerAmount")
	}
	takerAmt, ok := new(big.Int).SetString(signed["takerAmount"].(string), 10)
	if !ok {
		t.Fatalf("takerAmount")
	}
	side := 0
	if strings.ToUpper(signed["side"].(string)) == "SELL" {
		side = 1
	}
	var salt *big.Int
	switch v := signed["salt"].(type) {
	case int64:
		salt = big.NewInt(v)
	case float64:
		salt = big.NewInt(int64(v))
	case json.Number:
		i, _ := v.Int64()
		salt = big.NewInt(i)
	default:
		t.Fatalf("salt type %T", signed["salt"])
	}
	return map[string]interface{}{
		"salt": salt, "maker": signed["maker"], "signer": signed["signer"],
		"tokenId": tokenID, "makerAmount": makerAmt, "takerAmount": takerAmt,
		"side": side, "signatureType": sigType1271, "timestamp": ts,
		"metadata": signed["metadata"], "builder": signed["builder"],
	}
}

// bytesEqual 简单 byte-slice 相等比较，避免引入 reflect.DeepEqual 开销。
func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
