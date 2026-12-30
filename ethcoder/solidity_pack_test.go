package ethcoder

import (
	"fmt"
	"math/big"
	"testing"

	"github.com/0xsequence/ethkit/go-ethereum/common"
	"github.com/stretchr/testify/assert"
)

func TestSolidityPack(t *testing.T) {
	// string
	{
		// ethers.utils.solidityPack(['string'], ['peϣer'])
		// "0x7065cfa36572"
		h, err := solidityArgumentPackHex("string", "peϣer", false)
		assert.NoError(t, err)
		assert.Equal(t, "0x7065cfa36572", h)
	}

	// address
	{
		// ethers.utils.solidityPack(['address'], ['0x39d28D4c4191a584acabe021F5B905887a6B5247'])
		// "0x39d28d4c4191a584acabe021f5b905887a6b5247"
		h, err := solidityArgumentPackHex("address", common.HexToAddress("0x39d28D4c4191a584acabe021F5B905887a6B5247"), false)
		assert.NoError(t, err)
		assert.Equal(t, "0x39d28d4c4191a584acabe021f5b905887a6b5247", h)
	}

	// bytes
	{
		// ethers.utils.solidityPack(['bytes'], [[0,1,2,3]])
		// "0x00010203"
		h, err := solidityArgumentPackHex("bytes", []byte{0, 1, 2, 3}, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x00010203", h)
	}

	// bool
	{
		// ethers.utils.solidityPack(['bool'], [true])
		// "0x01"
		h, err := solidityArgumentPackHex("bool", true, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x01", h)

		h, err = solidityArgumentPackHex("bool", false, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x00", h)
	}

	// uint256 / big.Int
	{
		// ethers.utils.solidityPack(['uint256'], [55])
		// "0x0000000000000000000000000000000000000000000000000000000000000037"
		h, err := solidityArgumentPackHex("uint256", big.NewInt(55), false)
		assert.NoError(t, err)
		assert.Equal(t, "0x0000000000000000000000000000000000000000000000000000000000000037", h)
	}

	// int64
	{
		// ethers.utils.solidityPack(['int64'], [4242])
		// 0x0000000000001092
		h, err := solidityArgumentPackHex("int64", int64(4242), false)
		assert.NoError(t, err)
		assert.Equal(t, "0x0000000000001092", h)
	}

	// int32
	{
		// ethers.utils.solidityPack(['int32'], [4242])
		// 0x00001092
		h, err := solidityArgumentPackHex("int32", int32(4242), false)
		assert.NoError(t, err)
		assert.Equal(t, "0x00001092", h)
	}

	// uint32
	{
		// ethers.utils.solidityPack(['uint32'], [4242])
		// 0x00001092
		h, err := solidityArgumentPackHex("uint32", uint32(4242), false)
		assert.NoError(t, err)
		assert.Equal(t, "0x00001092", h)
	}

	// bytes8
	{
		// ethers.utils.solidityPack(['bytes8'], [[0,1,2,3,4,5,6,7]])
		// "0x0001020304050607"
		h, err := solidityArgumentPackHex("bytes8", [8]byte{0, 1, 2, 3, 4, 5, 6, 7}, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x0001020304050607", h)
	}

	// address[]
	{
		// ethers.utils.solidityPack(['address[]'], [['0x39d28D4c4191a584acabe021F5B905887a6B5247']])
		// "0x00000000000000000000000039d28d4c4191a584acabe021f5b905887a6b5247"
		h, err := solidityArgumentPackHex("address[]", []common.Address{common.HexToAddress("0x39d28D4c4191a584acabe021F5B905887a6B5247")}, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x00000000000000000000000039d28d4c4191a584acabe021f5b905887a6b5247", h)
	}

	// string[]
	{
		// ethers.utils.solidityPack(['string[]'], [['sup','eth']])
		// "0x737570657468"
		h, err := solidityArgumentPackHex("string[]", []string{"sup", "eth"}, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x737570657468", h)
	}

	// bool[]
	{
		// ethers.utils.solidityPack(['bool[]'], [[true,true]])
		// "0x00000000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000001"
		h, err := solidityArgumentPackHex("bool[]", []bool{true, true}, false)
		assert.NoError(t, err)
		assert.Equal(t, "0x00000000000000000000000000000000000000000000000000000000000000010000000000000000000000000000000000000000000000000000000000000001", h)
	}
}

func TestSolidityPackNegativeNumbers(t *testing.T) {
	// ethers.utils.solidityPack(['int32'], [-42])
	h, err := solidityArgumentPackHex("int32", int32(-42), false)
	assert.NoError(t, err)
	assert.Equal(t, "0xffffffd6", h)

	// ethers.utils.solidityPack(['int256'], [-1])
	h, err = solidityArgumentPackHex("int256", big.NewInt(-1), false)
	assert.NoError(t, err)
	assert.Equal(t, "0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", h)

	// ethers.utils.solidityPack(['int8[]'], [[-1]])
	h, err = solidityArgumentPackHex("int8[]", []int8{-1}, false)
	assert.NoError(t, err)
	assert.Equal(t, "0xffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff", h)
}

func TestSolidityPackFixedBytesArray(t *testing.T) {
	// ethers.utils.solidityPack(['bytes4[]'], [['0x12345678']])
	h, err := solidityArgumentPackHex("bytes4[]", [][4]byte{{0x12, 0x34, 0x56, 0x78}}, false)
	assert.NoError(t, err)
	assert.Equal(t, "0x1234567800000000000000000000000000000000000000000000000000000000", h)
}

func TestSolidityPackNumberRange(t *testing.T) {
	pow := func(n uint) *big.Int { return new(big.Int).Lsh(big.NewInt(1), n) }
	sub1 := func(n *big.Int) *big.Int { return new(big.Int).Sub(n, big.NewInt(1)) }
	neg := func(n *big.Int) *big.Int { return new(big.Int).Neg(n) }

	testCases := []struct {
		typ      string
		min, max *big.Int
	}{
		{"uint8", big.NewInt(0), big.NewInt(255)},
		{"int8", big.NewInt(-128), big.NewInt(127)},
		{"uint256", big.NewInt(0), sub1(pow(256))},
		{"int256", neg(pow(255)), sub1(pow(255))},
	}
	for _, tc := range testCases {
		for _, isArray := range []bool{false, true} {
			for _, num := range []*big.Int{tc.min, tc.max} {
				_, err := solidityArgumentPack(tc.typ, num, isArray)
				assert.NoError(t, err, "%s %s", tc.typ, num)
			}
			for _, num := range []*big.Int{sub1(tc.min), new(big.Int).Add(tc.max, big.NewInt(1)), neg(pow(256)), pow(256)} {
				_, err := solidityArgumentPack(tc.typ, num, isArray)
				assert.Error(t, err, "%s %s", tc.typ, num)
			}
		}
	}
}

func TestTypedDataNumberOverflow(t *testing.T) {
	for typ, value := range map[string]string{
		"uint256": new(big.Int).Lsh(big.NewInt(1), 256).String(),
		"int256":  new(big.Int).Neg(new(big.Int).Lsh(big.NewInt(1), 256)).String(),
	} {
		typedData, err := TypedDataFromJSON(fmt.Sprintf(`{
			"types": {
				"EIP712Domain": [{"name": "name", "type": "string"}],
				"Data": [{"name": "value", "type": "%s"}]
			},
			"primaryType": "Data",
			"domain": {"name": "Test"},
			"message": {"value": "%s"}
		}`, typ, value))
		if err == nil {
			_, err = typedData.EncodeDigest()
		}
		assert.Error(t, err, typ)
	}
}

func TestABIUnmarshalStringValuesNumberRange(t *testing.T) {
	pow := func(n uint) string { return new(big.Int).Lsh(big.NewInt(1), n).String() }

	for typ, value := range map[string]string{
		"uint24": "16777215", "int24": "-8388608", "uint160": "1", "uint": "1", "int": "-1",
	} {
		_, err := ABIUnmarshalStringValuesAny([]string{typ}, []any{value})
		assert.NoError(t, err, "%s %s", typ, value)
	}
	for typ, value := range map[string]string{
		"uint24": "16777216", "int24": "-8388609", "uint160": pow(160), "uint256": pow(256),
		"int256": pow(255), "uint": pow(256), "int": "-" + pow(256), "uint128": "-1",
	} {
		_, err := ABIUnmarshalStringValuesAny([]string{typ}, []any{value})
		assert.Error(t, err, "%s %s", typ, value)
	}
}
