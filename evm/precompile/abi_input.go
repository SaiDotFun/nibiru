package precompile

import (
	"errors"
	"math/big"

	gethabi "github.com/ethereum/go-ethereum/accounts/abi"
)

const abiWordBytes = 32

var errABIDecodeBudget = errors.New("ABI arguments exceed the encoded input budget")

// An ABI encoder writes disjoint heads and tails. Charge each reference before
// Unpack so repeated references cannot expand the work beyond the input size.
func checkABIDecodeBudget(args gethabi.Arguments, input []byte) error {
	budget := abiDecodeBudget(len(input))
	offset := 0
	for i := range args {
		width, err := budget.checkHead(&args[i].Type, input, offset)
		if err != nil {
			return err
		}
		offset += width
	}
	return nil
}

type abiDecodeBudget int

func (b *abiDecodeBudget) charge(size int) error {
	if size < 0 || size > int(*b) {
		return errABIDecodeBudget
	}
	*b -= abiDecodeBudget(size)
	return nil
}

// abiHeadLayout gives the inline width, or a single offset word for a dynamic type.
func abiHeadLayout(typ *gethabi.Type) (width int, dynamic bool) {
	switch typ.T {
	case gethabi.StringTy, gethabi.BytesTy, gethabi.SliceTy:
		return abiWordBytes, true
	case gethabi.ArrayTy:
		width, dynamic := abiHeadLayout(typ.Elem)
		if dynamic {
			return abiWordBytes, true
		}
		return typ.Size * width, false
	case gethabi.TupleTy:
		for _, field := range typ.TupleElems {
			fieldWidth, dynamic := abiHeadLayout(field)
			if dynamic {
				return abiWordBytes, true
			}
			width += fieldWidth
		}
		return width, false
	default:
		return abiWordBytes, false
	}
}

func abiInputWord(input []byte, limit int) (int, error) {
	if len(input) < abiWordBytes {
		return 0, errABIDecodeBudget
	}
	var word big.Int
	word.SetBytes(input[:abiWordBytes])
	if !word.IsUint64() || word.Uint64() > uint64(limit) {
		return 0, errABIDecodeBudget
	}
	return int(word.Uint64()), nil
}

func (b *abiDecodeBudget) checkHead(typ *gethabi.Type, input []byte, offset int) (int, error) {
	width, dynamic := abiHeadLayout(typ)
	if offset > len(input) || width > len(input)-offset {
		return 0, errABIDecodeBudget
	}
	if err := b.charge(width); err != nil {
		return 0, err
	}
	if !dynamic {
		return width, nil
	}
	tail, err := abiInputWord(input[offset:], len(input))
	if err != nil {
		return 0, err
	}
	return width, b.checkTail(typ, input[tail:])
}

func (b *abiDecodeBudget) checkTail(typ *gethabi.Type, input []byte) error {
	switch typ.T {
	case gethabi.StringTy, gethabi.BytesTy, gethabi.SliceTy:
		length, err := abiInputWord(input, len(input)-abiWordBytes)
		if err != nil {
			return err
		}
		if err := b.charge(abiWordBytes); err != nil {
			return err
		}
		if typ.T != gethabi.SliceTy {
			return b.charge(length)
		}
		// Dynamic array offsets are relative to the element area after the length word.
		return b.checkArray(typ.Elem, input[abiWordBytes:], length)
	case gethabi.ArrayTy:
		return b.checkArray(typ.Elem, input, typ.Size)
	case gethabi.TupleTy:
		offset := 0
		for _, field := range typ.TupleElems {
			width, err := b.checkHead(field, input, offset)
			if err != nil {
				return err
			}
			offset += width
		}
		return nil
	default:
		return errABIDecodeBudget
	}
}

func (b *abiDecodeBudget) checkArray(elem *gethabi.Type, input []byte, count int) error {
	width, dynamic := abiHeadLayout(elem)
	width = max(width, abiWordBytes)
	if count > len(input)/width || count > int(*b)/width {
		return errABIDecodeBudget
	}
	if !dynamic {
		return b.charge(count * width)
	}
	for i := range count {
		if _, err := b.checkHead(elem, input, i*width); err != nil {
			return err
		}
	}
	return nil
}
