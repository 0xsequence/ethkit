package ethcoder

import (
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

func TestSolidityPackNumberOverflow(t *testing.T) {
	limit := new(big.Int).Lsh(big.NewInt(1), 256)
	below := new(big.Int).Neg(new(big.Int).Add(limit, big.NewInt(1)))

	for _, typ := range []string{"uint256", "uint256[]"} {
		for _, num := range []*big.Int{limit, below} {
			var value interface{} = num
			if typ == "uint256[]" {
				value = []*big.Int{num}
			}
			_, err := SolidityPack([]string{typ}, []interface{}{value})
			assert.Error(t, err, "%s %s", typ, num)
		}
	}

	_, err := SolidityPack([]string{"uint8"}, []interface{}{big.NewInt(256)})
	assert.Error(t, err)
}

func TestTypedDataNumberOverflow(t *testing.T) {
	typedData, err := TypedDataFromJSON(`{
		"types": {
			"EIP712Domain": [{"name": "name", "type": "string"}],
			"Data": [{"name": "value", "type": "uint256"}]
		},
		"primaryType": "Data",
		"domain": {"name": "Test"},
		"message": {"value": "115792089237316195423570985008687907853269984665640564039457584007913129639936"}
	}`)
	if err == nil {
		_, err = typedData.EncodeDigest()
	}
	assert.Error(t, err)
}
