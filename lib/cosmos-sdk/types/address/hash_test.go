package address

import (
	"crypto/sha256"
	"testing"

	"github.com/stretchr/testify/suite"

	"github.com/NibiruChain/nibiru/v2/bft/crypto/tmhash"
)

func TestAddressSuite(t *testing.T) {
	suite.Run(t, new(AddressSuite))
}

type AddressSuite struct{ suite.Suite }

func (suite *AddressSuite) TestHash() {
	assert := suite.Assert()
	typ := "1"
	key := []byte{1}
	part1 := sha256.Sum256([]byte(typ))
	expected := sha256.Sum256(append(part1[:], key...))
	received := Hash(typ, key)
	assert.Equal(expected[:], received, "must create a correct address")

	received = Hash("other", key)
	assert.NotEqual(expected[:], received, "must create a correct address")
	assert.Len(received, Len, "must have correct length")
}

func (suite *AddressSuite) TestModule() {
	assert := suite.Assert()
	modName, key := "myModule", []byte{1, 2}

	addrLegacy := Module(modName)
	assert.Equal(tmhash.SumTruncated([]byte(modName)), addrLegacy,
		"when no derivation keys, we fall back to the legacy module address using sha256 of the module name")

	addr := Module(modName, key)
	assert.Len(addr, Len, "must have correct address length")
	assert.NotEqual(addrLegacy, addr,
		"when derivation key is specified, it must generate non legacy module address")

	addr2 := Module("myModule2", key)
	assert.NotEqual(addr, addr2, "changing module name must change address")

	k1 := []byte{1, 2, 3}
	addr3 := Module(modName, k1)
	assert.NotEqual(addr, addr3, "changing key must change address")
	assert.NotEqual(addr2, addr3, "changing key must change address")

	addr4 := Module(modName, k1, k1)
	assert.Equal(Derive(addr3, k1), addr4)

	k2 := []byte{0, 0, 7}
	addr5 := Module(modName, k1, k1, k2)
	assert.Equal(Derive(addr4, k2), addr5)
}

func (suite *AddressSuite) TestDerive() {
	assert := suite.Assert()
	addr, key1, key2 := []byte{1, 2}, []byte{3, 4}, []byte{1, 2}
	d1 := Derive(addr, key1)
	d2 := Derive(addr, key2)
	d3 := Derive(key1, key2)
	assert.Len(d1, Len)
	assert.Len(d2, Len)
	assert.Len(d3, Len)

	assert.NotEqual(d1, d2)
	assert.NotEqual(d1, d3)
	assert.NotEqual(d2, d3)
}
