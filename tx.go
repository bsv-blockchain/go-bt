package bt

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"math"
	"sync/atomic"

	crypto "github.com/bsv-blockchain/go-sdk/primitives/hash"
	"github.com/pkg/errors"

	"github.com/bsv-blockchain/go-bt/v2/bscript"
	"github.com/bsv-blockchain/go-bt/v2/chainhash"
)

/*
General format of a Bitcoin transaction (inside a block)
--------------------------------------------------------
Field            Description                                                               Size

Version no	     currently 1	                                                           4 bytes

In-counter  	 positive integer VI = VarInt                                              1 - 9 bytes

list of Inputs	 the first input of the first transaction is also called "coinbase"        <in-counter>-many Inputs
                 (its content was ignored in earlier versions)

Out-counter    	 positive integer VI = VarInt                                              1 - 9 bytes

list of Outputs  the Outputs of the first transaction spend the mined                      <out-counter>-many Outputs
								 bitcoins for the block

lock_time        if non-zero and sequence numbers are < 0xFFFFFFFF: block height or        4 bytes
                 timestamp when transaction is final
--------------------------------------------------------
*/

// Tx wraps a bitcoin transaction
//
// DO NOT CHANGE ORDER - Optimized memory via malign
type Tx struct {
	Inputs   []*Input  `json:"inputs"`
	Outputs  []*Output `json:"outputs"`
	Version  uint32    `json:"version"`
	LockTime uint32    `json:"locktime"`
	extended bool

	// local cache of the txid
	txHash atomic.Pointer[chainhash.Hash]
}

// ExtendedTx wraps a *bt.Tx and provides a method to convert it back to *bt.Tx.
type ExtendedTx struct {
	*Tx
}

// ToTx returns the underlying *bt.Tx from the ExtendedTx.
func (etx *ExtendedTx) ToTx() *Tx {
	return etx.Tx
}

// Txs a collection of *bt.Tx.
type Txs []*Tx

// NewTx creates a new transaction object with default values.
func NewTx() *Tx {
	return &Tx{Version: 1, LockTime: 0, Inputs: make([]*Input, 0)}
}

// NewTxFromString takes a toBytesHelper string representation of a bitcoin transaction
// and returns a Tx object.
func NewTxFromString(str string) (*Tx, error) {
	bb, err := hex.DecodeString(str)
	if err != nil {
		return nil, err
	}

	return NewTxFromBytes(bb)
}

// NewTxFromBytes takes an array of bytes, constructs a Tx and returns it.
// This function assumes that the byte slice contains exactly 1 transaction.
func NewTxFromBytes(b []byte) (*Tx, error) {
	tx, used, err := NewTxFromStream(b)
	if err != nil {
		return nil, err
	}

	if used != len(b) {
		return nil, ErrNLockTimeLength
	}

	return tx, nil
}

// NewTxFromStream takes an array of bytes and constructs a Tx from it, returning the Tx and the bytes used.
// Despite the name, this is not reading a stream in the true sense: it is a byte slice that contains
// many transactions one after another.
func NewTxFromStream(b []byte) (*Tx, int, error) {
	tx := Tx{}

	bytesRead, err := tx.ReadFrom(bytes.NewReader(b))

	return &tx, int(bytesRead), err
}

// ReadFrom reads from the `io.Reader` into the `bt.Tx`.
func (tx *Tx) ReadFrom(r io.Reader) (int64, error) {
	return tx.ReadFromWithArena(r, nil)
}

// ReadFromWithArena decodes a Tx from r. When a is non-nil, per-script byte
// slices (input UnlockingScript / PreviousTxScript, output LockingScript)
// are drawn from the arena; those slices remain valid only until the next
// arena.Reset or ResetAndShrink call. When a is nil, scripts are heap-
// allocated via make([]byte, n) and there is no arena lifetime restriction
// — this nil-arena path is the implementation used by the standard
// (non-arena) Tx.ReadFrom.
//
// Tx field semantics (Version, LockTime, Inputs/Outputs slice headers) are
// identical to ReadFrom.
func (tx *Tx) ReadFromWithArena(r io.Reader, a *Arena) (int64, error) {
	*tx = Tx{}
	var bytesRead int64

	var n64 int64
	var err error

	var version [4]byte
	n, err := io.ReadFull(r, version[:])
	bytesRead += int64(n)
	if err != nil {
		return bytesRead, err
	}
	tx.Version = binary.LittleEndian.Uint32(version[:])

	var inputCount VarInt
	n64, err = inputCount.ReadFrom(r)
	bytesRead += n64
	if err != nil {
		return bytesRead, err
	}

	var outputCount VarInt
	var locktime [4]byte

	if inputCount == 0 {
		n64, err = outputCount.ReadFrom(r)
		bytesRead += n64
		if err != nil {
			return bytesRead, err
		}

		if outputCount == 0 {
			n, err = io.ReadFull(r, locktime[:])
			bytesRead += int64(n)
			if err != nil {
				return bytesRead, err
			}

			if binary.BigEndian.Uint32(locktime[:]) != 0xEF {
				tx.LockTime = binary.LittleEndian.Uint32(locktime[:])
				return bytesRead, nil
			}

			tx.extended = true

			n64, err = inputCount.ReadFrom(r)
			bytesRead += n64
			if err != nil {
				return bytesRead, err
			}
		}
	}

	for i := uint64(0); i < uint64(inputCount); i++ {
		input := &Input{}
		if tx.extended {
			n64, err = input.ReadFromExtendedWithArena(r, a)
		} else {
			n64, err = input.ReadFromWithArena(r, a)
		}
		bytesRead += n64
		if err != nil {
			return bytesRead, err
		}
		tx.Inputs = append(tx.Inputs, input)
	}

	if inputCount > 0 || tx.extended {
		n64, err = outputCount.ReadFrom(r)
		bytesRead += n64
		if err != nil {
			return bytesRead, err
		}
	}

	for i := uint64(0); i < uint64(outputCount); i++ {
		output := new(Output)
		n64, err = output.ReadFromWithArena(r, a)
		bytesRead += n64
		if err != nil {
			return bytesRead, err
		}
		tx.Outputs = append(tx.Outputs, output)
	}

	n, err = io.ReadFull(r, locktime[:])
	bytesRead += int64(n)
	if err != nil {
		return bytesRead, err
	}
	tx.LockTime = binary.LittleEndian.Uint32(locktime[:])

	return bytesRead, nil
}

// maxTxsInitialAlloc caps the initial capacity pre-allocated by Txs.ReadFrom
// from the untrusted leading varint tx-count. The count comes from the stream
// and is not bounded by any remaining-length check (r is a streaming
// io.Reader), so it must not size the slice directly: a 9-byte "ff..ff" varint
// declares 2^64-1 txs and would otherwise force make([]*Tx, 2^64-1), which
// panics (makeslice: len out of range) or exhausts memory before a single tx
// is read. 8,192 pointers is 64 KiB on 64-bit, the same amount scriptReadChunk
// lets a declared script length buy. Larger blocks grow the slice via append as
// their txs are decoded.
const maxTxsInitialAlloc = 8 * 1024

// ReadFrom txs from a block in a `bt.Txs`. This assumes a preceding varint detailing
// the total number of txs that the reader will provide.
func (tt *Txs) ReadFrom(r io.Reader) (int64, error) {
	var bytesRead int64

	var txCount VarInt
	n, err := txCount.ReadFrom(r)
	bytesRead += n
	if err != nil {
		return bytesRead, err
	}

	*tt = make([]*Tx, 0, int(min(uint64(txCount), uint64(maxTxsInitialAlloc))))

	for i := uint64(0); i < uint64(txCount); i++ {
		tx := new(Tx)
		n, err := tx.ReadFrom(r)
		bytesRead += n
		if err != nil {
			return bytesRead, err
		}

		*tt = append(*tt, tx)
	}

	return bytesRead, nil
}

// HasDataOutputs returns true if the transaction has
// at least one data (OP_RETURN) output in it.
func (tx *Tx) HasDataOutputs() bool {
	for _, out := range tx.Outputs {
		if out.LockingScript.IsData() {
			return true
		}
	}
	return false
}

// InputIdx will return the input at the specified index.
//
// This will consume an overflow error and simply return nil if the input
// isn't found at the index.
func (tx *Tx) InputIdx(i int) *Input {
	if i > tx.InputCount()-1 {
		return nil
	}
	return tx.Inputs[i]
}

// OutputIdx will return the output at the specified index.
//
// This will consume an overflow error and simply return nil if the output
// isn't found at the index.
func (tx *Tx) OutputIdx(i int) *Output {
	if i > tx.OutputCount()-1 {
		return nil
	}
	return tx.Outputs[i]
}

// IsCoinbase determines if this transaction is a coinbase by
// checking if the tx input is a standard coinbase input.
func (tx *Tx) IsCoinbase() bool {
	if len(tx.Inputs) != 1 {
		return false
	}

	cbi := make([]byte, 32)

	if !bytes.Equal(tx.Inputs[0].PreviousTxID(), cbi) {
		return false
	}

	if tx.Inputs[0].PreviousTxOutIndex == DefaultSequenceNumber || tx.Inputs[0].SequenceNumber == DefaultSequenceNumber {
		return true
	}

	return false
}

// IsExtended checks if the transaction is in extended format.
func (tx *Tx) IsExtended() bool {
	if tx == nil || tx.Inputs == nil {
		return false
	}

	if tx.extended {
		return true
	}

	for _, input := range tx.Inputs {
		if input.PreviousTxScript == nil {
			return false
		}
	}

	return true
}

// SetExtended sets the extended flag for the transaction.
func (tx *Tx) SetExtended(extended bool) {
	tx.extended = extended
}

// ToExtendedTx converts the Tx to an ExtendedTx if it is already extended.
func (tx *Tx) ToExtendedTx() *ExtendedTx {
	if tx == nil {
		return nil
	}

	if !tx.IsExtended() {
		return nil
	}

	return &ExtendedTx{
		Tx: tx,
	}
}

// TxID returns the transaction ID of the transaction
// (which is also the transaction hash).
func (tx *Tx) TxID() string {
	return tx.TxIDChainHash().String()
}

// SetTxHash should only be used when the transaction hash is known and the transaction will not change,
// this can be used to optimize processes that depend on the txid and avoid recalculating it
func (tx *Tx) SetTxHash(hash *chainhash.Hash) {
	tx.txHash.Store(hash)
}

// TxIDChainHash returns the transaction ID as a chainhash.Hash.
func (tx *Tx) TxIDChainHash() *chainhash.Hash {
	txHash := tx.txHash.Load()
	if txHash != nil {
		return txHash
	}

	hash := chainhash.DoubleHashH(tx.Bytes())
	return &hash
}

// HashTxIDInto computes the transaction's txid (double-SHA256 of the
// standard serialization), reusing the caller's scratch buffer for
// serialization. The returned scratch slice may share backing memory with
// the input — callers should always rebind it
// (h, scratch = tx.HashTxIDInto(scratch)).
//
// If the transaction's hash has already been cached via SetTxHash, the
// scratch buffer is passed through unchanged and no allocation occurs.
// TxIDChainHash itself does not populate the cache; only SetTxHash does.
//
// Allocations beyond the caller-owned scratch are zero (assuming scratch
// has sufficient capacity for tx.Size()).
func (tx *Tx) HashTxIDInto(scratch []byte) (chainhash.Hash, []byte) {
	if h := tx.txHash.Load(); h != nil {
		return *h, scratch
	}
	scratch = scratch[:0]
	scratch = tx.AppendBytes(scratch)
	return chainhash.DoubleHashH(scratch), scratch
}

// String encodes the transaction into a hex string.
func (tx *Tx) String() string {
	return hex.EncodeToString(tx.Bytes())
}

// IsValidTxID will check that the txid bytes are valid.
//
// A txid should be of 32 bytes length.
func IsValidTxID(txid *chainhash.Hash) bool {
	return txid != nil && len(txid) == 32
}

// Bytes encodes the transaction into a byte array.
// See https://chainquery.com/bitcoin-cli/decoderawtransaction
func (tx *Tx) Bytes() []byte {
	return tx.toBytesHelper(0, nil, false)
}

// AppendBytes appends the serialized transaction to dst and returns the
// extended slice. When dst has sufficient capacity (e.g. pre-allocated via
// tx.Size()), this method performs zero heap allocations.
func (tx *Tx) AppendBytes(dst []byte) []byte {
	return tx.appendBytesHelper(dst, 0, nil, false)
}

// ExtendedBytes outputs the transaction into a byte array in extended format
// (with PreviousTxSatoshis and PreviousTXScript included)
func (tx *Tx) ExtendedBytes() []byte {
	return tx.toBytesHelper(0, nil, true)
}

// SerializeBytes returns the serialized byte representation of the transaction.
// If the transaction is in extended format, it includes additional data such as
// PreviousTxSatoshis and PreviousTxScript.
func (tx *Tx) SerializeBytes() []byte {
	if tx.IsExtended() {
		return tx.ExtendedBytes()
	}

	return tx.Bytes()
}

// ExtendedBytesMax behaves like ExtendedBytes but refuses to allocate a
// representation larger than limit bytes. When the extended size exceeds limit it
// returns an error wrapping ErrTxTooLarge (matchable with errors.Is) and does not
// allocate the representation, letting a caller reject or reroute an oversized
// transaction before it materializes in memory. A limit equal to the extended
// size is allowed.
func (tx *Tx) ExtendedBytesMax(limit uint64) ([]byte, error) {
	if sz := tx.ExtendedSize(); sz > limit {
		return nil, errors.Wrapf(ErrTxTooLarge, "extended tx size %d exceeds limit %d", sz, limit)
	}

	return tx.ExtendedBytes(), nil
}

// SerializeBytesMax behaves like SerializeBytes - extended format when the
// transaction is extended, otherwise standard - but refuses to allocate a
// representation larger than limit bytes, returning an error wrapping
// ErrTxTooLarge (matchable with errors.Is) instead. A limit equal to the
// serialized size is allowed.
func (tx *Tx) SerializeBytesMax(limit uint64) ([]byte, error) {
	if tx.IsExtended() {
		return tx.ExtendedBytesMax(limit)
	}

	if sz := uint64(tx.Size()); sz > limit {
		return nil, errors.Wrapf(ErrTxTooLarge, "tx size %d exceeds limit %d", sz, limit)
	}

	return tx.Bytes(), nil
}

// BytesWithClearedInputs encodes the transaction into a byte array but clears its Inputs first.
// This is used when signing transactions.
func (tx *Tx) BytesWithClearedInputs(index int, lockingScript []byte) []byte {
	return tx.toBytesHelper(index, lockingScript, false)
}

// cloneScript returns a heap-owned deep copy of s. Used by Clone, ShallowClone,
// and CloneTx so the returned clone is independent of any shared backing
// (in particular, arena-allocated script bytes from ReadFromWithArena).
func cloneScript(s *bscript.Script) *bscript.Script {
	if s == nil {
		return nil
	}
	if len(*s) == 0 {
		empty := bscript.Script([]byte{})
		return &empty
	}
	buf := make([]byte, len(*s))
	copy(buf, *s)
	out := bscript.Script(buf)
	return &out
}

// CloneTx returns a clone of the tx by bytes
func (tx *Tx) CloneTx() *Tx {
	// Ignore erring as byte slice passed in is created from valid tx
	clone, err := NewTxFromBytes(tx.Bytes())
	if err != nil {
		log.Fatal(err)
	}

	for i, input := range tx.Inputs {
		clone.Inputs[i].PreviousTxSatoshis = input.PreviousTxSatoshis
		clone.Inputs[i].PreviousTxScript = cloneScript(input.PreviousTxScript)
	}

	return clone
}

// Clone returns a clone of the tx
func (tx *Tx) Clone() *Tx {
	// Creating a new Tx from scratch is much faster than cloning from bytes
	// ~ 420ns/op vs. 2200ns/op of the above function in benchmarking
	// this matters as we clone txs a couple of times when verifying signatures
	clone := &Tx{
		Version:  tx.Version,
		LockTime: tx.LockTime,
		Inputs:   make([]*Input, len(tx.Inputs)),
		Outputs:  make([]*Output, len(tx.Outputs)),
	}

	for i, input := range tx.Inputs {
		clone.Inputs[i] = &Input{
			previousTxIDHash:   (*chainhash.Hash)(input.previousTxIDHash[:]),
			PreviousTxSatoshis: input.PreviousTxSatoshis,
			PreviousTxOutIndex: input.PreviousTxOutIndex,
			SequenceNumber:     input.SequenceNumber,
		}
		clone.Inputs[i].UnlockingScript = cloneScript(input.UnlockingScript)
		clone.Inputs[i].PreviousTxScript = cloneScript(input.PreviousTxScript)
	}

	for i, output := range tx.Outputs {
		clone.Outputs[i] = &Output{
			Satoshis: output.Satoshis,
		}
		clone.Outputs[i].LockingScript = cloneScript(output.LockingScript)
	}

	return clone
}

// ShallowClone returns a clone of the tx. Version, LockTime, and per-input
// fields used during signing are copied; script bytes are deep-copied so the
// clone is safe against arena resets and in-place mutation of script bytes.
//
// Creating a new Tx from scratch is much faster than cloning from bytes
// (~420ns/op vs. ~2200ns/op); this matters as we clone txs a couple of times
// when verifying signatures.
func (tx *Tx) ShallowClone() *Tx {
	clone := &Tx{
		Version:  tx.Version,
		LockTime: tx.LockTime,
		Inputs:   make([]*Input, len(tx.Inputs)),
		Outputs:  make([]*Output, len(tx.Outputs)),
	}

	for i, input := range tx.Inputs {
		clone.Inputs[i] = &Input{
			previousTxIDHash:   (*chainhash.Hash)(input.previousTxIDHash[:]),
			PreviousTxSatoshis: input.PreviousTxSatoshis,
			PreviousTxOutIndex: input.PreviousTxOutIndex,
			SequenceNumber:     input.SequenceNumber,
		}
		clone.Inputs[i].UnlockingScript = cloneScript(input.UnlockingScript)
		clone.Inputs[i].PreviousTxScript = cloneScript(input.PreviousTxScript)
	}

	for i, output := range tx.Outputs {
		clone.Outputs[i] = &Output{
			Satoshis: output.Satoshis,
		}
		clone.Outputs[i].LockingScript = cloneScript(output.LockingScript)
	}

	return clone
}

// NodeJSON returns a wrapped *bt.Tx for marshaling/unmarshalling into a node tx format.
//
// Marshaling usage example:
//
//	bb, err := json.Marshal(tx.NodeJSON())
//
// Unmarshalling usage example:
//
//	tx := bt.NewTx()
//	if err := json.Unmarshal(bb, tx.NodeJSON()); err != nil {}
func (tx *Tx) NodeJSON() interface{} {
	return &nodeTxWrapper{Tx: tx}
}

// NodeJSON returns a wrapped bt.Txs for marshaling/unmarshalling into a node tx format.
//
// Marshaling usage example:
//
//	bb, err := json.Marshal(txs.NodeJSON())
//
// Unmarshalling usage example:
//
//	var txs bt.Txs
//	if err := json.Unmarshal(bb, txs.NodeJSON()); err != nil {}
func (tt *Txs) NodeJSON() interface{} {
	return (*nodeTxsWrapper)(tt)
}

// toBytesHelper encodes the transaction into a byte array.
// It pre-computes the exact size to allocate once, then delegates
// to appendBytesHelper for zero-alloc serialization.
func (tx *Tx) toBytesHelper(index int, lockingScript []byte, extended bool) []byte {
	capHint := tx.Size()

	// The extended representation is larger than Size() reports (marker plus the
	// spent output per input), so pre-size it with ExtendedSize() to avoid the
	// slice re-growing mid-serialisation. Only do this for the plain extended
	// path (lockingScript == nil), which is the exact shape ExtendedSize models;
	// the guard keeps the int conversion safe for pathologically large sizes.
	if extended && lockingScript == nil {
		if es := tx.ExtendedSize(); es <= uint64(math.MaxInt) {
			capHint = int(es)
		}
	}

	h := make([]byte, 0, capHint)

	return tx.appendBytesHelper(h, index, lockingScript, extended)
}

// appendBytesHelper appends the serialized transaction to h without allocating
// (provided h has sufficient capacity). This is the core serialization method
// shared by both Bytes() and AppendBytes().
func (tx *Tx) appendBytesHelper(h []byte, index int, lockingScript []byte, extended bool) []byte {
	h = append(
		h,
		byte(tx.Version),
		byte(tx.Version>>8),
		byte(tx.Version>>16),
		byte(tx.Version>>24),
	)

	if extended {
		h = append(h, 0x00, 0x00, 0x00, 0x00, 0x00, 0xEF)
	}

	h = VarInt(uint64(len(tx.Inputs))).AppendTo(h)

	for i, in := range tx.Inputs {
		if i == index && lockingScript != nil {
			h = VarInt(uint64(len(lockingScript))).AppendTo(h)
			h = append(h, lockingScript...)
		} else {
			if extended {
				h = in.appendExtendedTo(h, lockingScript != nil)
			} else {
				h = in.appendTo(h, lockingScript != nil)
			}
		}
	}

	h = VarInt(uint64(len(tx.Outputs))).AppendTo(h)
	for _, out := range tx.Outputs {
		h = out.appendTo(h)
	}

	return append(
		h,
		byte(tx.LockTime),
		byte(tx.LockTime>>8),
		byte(tx.LockTime>>16),
		byte(tx.LockTime>>24),
	)
}

// TxSize contains the size breakdown of a transaction
// including the breakdown of data bytes vs. standard bytes.
// This information can be used when calculating fees.
type TxSize struct {
	// TotalBytes are the number of bytes for the entire tx.
	TotalBytes uint64
	// TotalStdBytes are the number of bytes for the tx minus the data bytes.
	TotalStdBytes uint64
	// TotalDataBytes is the size in bytes of the op_return / data outputs.
	TotalDataBytes uint64
}

// WriteTo writes the serialized transaction directly to w in standard format
// without allocating an intermediate byte slice.
func (tx *Tx) WriteTo(w io.Writer) (int64, error) {
	p := newPartWriter(w)
	defer p.release()

	tx.writeTo(p)

	return p.finish()
}

// writeTo appends the transaction in standard format.
func (tx *Tx) writeTo(p *partWriter) {
	p.u32(tx.Version)
	p.varInt(uint64(len(tx.Inputs)))

	for _, in := range tx.Inputs {
		in.writeTo(p)
	}

	tx.writeOutputsAndLockTime(p)
}

// writeOutputsAndLockTime appends the part the standard and extended formats
// share, which is everything after the inputs.
func (tx *Tx) writeOutputsAndLockTime(p *partWriter) {
	p.varInt(uint64(len(tx.Outputs)))

	for _, out := range tx.Outputs {
		out.writeTo(p)
	}

	p.u32(tx.LockTime)
}

// WriteExtendedTo writes the serialized transaction directly to w in extended
// format (with PreviousTxSatoshis and PreviousTxScript) without allocating
// an intermediate byte slice.
func (tx *Tx) WriteExtendedTo(w io.Writer) (int64, error) {
	p := newPartWriter(w)
	defer p.release()

	tx.writeExtendedTo(p)

	return p.finish()
}

// writeExtendedTo appends the transaction in extended format: the standard
// header, then the six-byte extended marker, then inputs that each carry the
// output they spend.
func (tx *Tx) writeExtendedTo(p *partWriter) {
	p.u32(tx.Version)
	p.raw(extendedMarker[:])
	p.varInt(uint64(len(tx.Inputs)))

	for _, in := range tx.Inputs {
		in.writeExtendedTo(p)
	}

	tx.writeOutputsAndLockTime(p)
}

// SerializeTo writes the transaction to w using extended format if the
// transaction is extended, otherwise standard format. No intermediate
// byte slice is allocated.
func (tx *Tx) SerializeTo(w io.Writer) (int64, error) {
	p := newPartWriter(w)
	defer p.release()

	if tx.IsExtended() {
		tx.writeExtendedTo(p)
	} else {
		tx.writeTo(p)
	}

	return p.finish()
}

// Size will return the size of tx in bytes without
// serializing the transaction. This is a zero-allocation
// calculation based on the structure fields.
func (tx *Tx) Size() int {
	// version(4) + locktime(4)
	size := 8

	// varint for input count
	size += VarInt(uint64(len(tx.Inputs))).Length()

	for _, in := range tx.Inputs {
		size += in.Size()
	}

	// varint for output count
	size += VarInt(uint64(len(tx.Outputs))).Length()

	for _, out := range tx.Outputs {
		size += out.Size()
	}

	return size
}

// ExtendedSize returns the size in bytes of the transaction serialized in
// extended format - the representation produced by ExtendedBytes and
// WriteExtendedTo, which carries the marker plus every spent output's satoshis
// and locking script. It is computed from the structure fields without
// allocating, and always reflects the extended shape regardless of whether
// IsExtended reports true.
//
// It returns uint64 (unlike Size, which returns int) because a consensus-valid
// transaction's extended representation can exceed what an int holds on a 32-bit
// platform and can exceed 2^31 anywhere; a caller can compare it against a
// resource budget and reject or reroute an oversized transaction before
// allocating. See ExtendedBytesMax for a helper that does exactly that.
func (tx *Tx) ExtendedSize() uint64 {
	// version(4) + extended marker(6) + locktime(4)
	size := uint64(14)

	// varint for input count
	size += uint64(VarInt(uint64(len(tx.Inputs))).Length())

	for _, in := range tx.Inputs {
		size += in.ExtendedSize()
	}

	// varint for output count
	size += uint64(VarInt(uint64(len(tx.Outputs))).Length())

	for _, out := range tx.Outputs {
		size += uint64(out.Size())
	}

	return size
}

// SizeWithTypes will return the size of tx in bytes
// and include the different data types (std/data/etc.).
func (tx *Tx) SizeWithTypes() *TxSize {
	totBytes := tx.Size()

	// calculate data outputs
	dataLen := 0
	for _, d := range tx.Outputs {
		if d.LockingScript.IsData() {
			dataLen += len(*d.LockingScript)
		}
	}
	return &TxSize{
		TotalBytes:     uint64(totBytes),
		TotalStdBytes:  uint64(totBytes - dataLen),
		TotalDataBytes: uint64(dataLen),
	}
}

// EstimateSize will return the size of tx in bytes and will add 107 bytes
// to the unlocking script of any unsigned inputs (only P2PKH for now) found
// to give a final size estimate of the tx size.
func (tx *Tx) EstimateSize() (int, error) {
	tempTx, err := tx.estimatedFinalTx()
	if err != nil {
		return 0, err
	}

	return tempTx.Size(), nil
}

// EstimateSizeWithTypes will return the size of tx in bytes, including the
// different data types (std/data/etc.), and will add 107 bytes to the unlocking
// script of any unsigned inputs (only P2PKH for now) found to give a final size
// estimate of the tx size.
func (tx *Tx) EstimateSizeWithTypes() (*TxSize, error) {
	tempTx, err := tx.estimatedFinalTx()
	if err != nil {
		return nil, err
	}

	return tempTx.SizeWithTypes(), nil
}

// estimatedFinalTx will return a clone of the tx with all inputs
func (tx *Tx) estimatedFinalTx() (*Tx, error) {
	tempTx := tx.Clone()

	for i, in := range tempTx.Inputs {
		if in.PreviousTxScript == nil {
			return nil, fmt.Errorf("%w at index %d in order to calc expected UnlockingScript", ErrEmptyPreviousTxScript, i)
		}
		if !in.PreviousTxScript.IsP2PKH() && !in.PreviousTxScript.IsP2PKHInscription() {
			return nil, ErrUnsupportedScript
		}
		if in.UnlockingScript == nil || len(*in.UnlockingScript) == 0 {
			//nolint:lll // insert dummy p2pkh unlocking script (sig + pubkey)
			dummyUnlockingScript, _ := hex.DecodeString("4830450221009c13cbcbb16f2cfedc7abf3a4af1c3fe77df1180c0e7eee30d9bcc53ebda39da02207b258005f1bc3cf9dffa06edb358d6db2bcfc87f50516fac8e3f4686fc2a03df412103107feff22788a1fc8357240bf450fd7bca4bd45d5f8bac63818c5a7b67b03876")
			in.UnlockingScript = bscript.NewFromBytes(dummyUnlockingScript)
		}
	}
	return tempTx, nil
}

// TxFees is returned when CalculateFee is called and contains
// a breakdown of the fees including the total and the size breakdown of
// the tx in bytes.
type TxFees struct {
	// TotalFeePaid is the total number of fees this tx will pay.
	TotalFeePaid uint64
	// StdFeePaid is the amount of fee to cover the standard inputs and outputs, etc.
	StdFeePaid uint64
	// DataFeePaid is the amount of fee to cover the op_return data outputs.
	DataFeePaid uint64
}

// IsFeePaidEnough will calculate the fees that this transaction is paying
// including the individual fee types (std/data/etc.).
func (tx *Tx) IsFeePaidEnough(fees *FeeQuote) (bool, error) {
	expFeesPaid, err := tx.feesPaid(tx.SizeWithTypes(), fees)
	if err != nil {
		return false, err
	}
	totalInputSatoshis := tx.TotalInputSatoshis()
	totalOutputSatoshis := tx.TotalOutputSatoshis()

	if totalInputSatoshis < totalOutputSatoshis {
		return false, nil
	}

	actualFeePaid := totalInputSatoshis - totalOutputSatoshis
	return actualFeePaid >= expFeesPaid.TotalFeePaid, nil
}

// EstimateIsFeePaidEnough will calculate the fees that this transaction is paying
// including the individual fee types (std/data/etc.), and will add 107 bytes to the unlocking
// script of any unsigned inputs (only P2PKH for now) found to give a final size
// estimate of the tx size for fee calculation.
func (tx *Tx) EstimateIsFeePaidEnough(fees *FeeQuote) (bool, error) {
	tempTx, err := tx.estimatedFinalTx()
	if err != nil {
		return false, err
	}
	expFeesPaid, err := tempTx.feesPaid(tempTx.SizeWithTypes(), fees)
	if err != nil {
		return false, err
	}
	totalInputSatoshis := tempTx.TotalInputSatoshis()
	totalOutputSatoshis := tempTx.TotalOutputSatoshis()

	if totalInputSatoshis < totalOutputSatoshis {
		return false, nil
	}

	actualFeePaid := totalInputSatoshis - totalOutputSatoshis
	return actualFeePaid >= expFeesPaid.TotalFeePaid, nil
}

// EstimateFeesPaid will estimate how big the tx will be when finalized
// by estimating input unlocking scripts that have not yet been filled
// including the individual fee types (std/data/etc.).
func (tx *Tx) EstimateFeesPaid(fees *FeeQuote) (*TxFees, error) {
	size, err := tx.EstimateSizeWithTypes()
	if err != nil {
		return nil, err
	}
	return tx.feesPaid(size, fees)
}

// feesPaid will calculate the fees that this transaction is paying
func (tx *Tx) feesPaid(size *TxSize, fees *FeeQuote) (*TxFees, error) {
	// get fees
	stdFee, err := fees.Fee(FeeTypeStandard)
	if err != nil {
		return nil, err
	}
	dataFee, err := fees.Fee(FeeTypeData)
	if err != nil {
		return nil, err
	}

	txFees := &TxFees{
		StdFeePaid:  size.TotalStdBytes * uint64(stdFee.MiningFee.Satoshis) / uint64(stdFee.MiningFee.Bytes),
		DataFeePaid: size.TotalDataBytes * uint64(dataFee.MiningFee.Satoshis) / uint64(dataFee.MiningFee.Bytes),
	}
	txFees.TotalFeePaid = txFees.StdFeePaid + txFees.DataFeePaid
	return txFees, nil
}

// estimateDeficit estimates the deficit of the transaction
func (tx *Tx) estimateDeficit(fees *FeeQuote) (uint64, error) {
	totalInputSatoshis := tx.TotalInputSatoshis()
	totalOutputSatoshis := tx.TotalOutputSatoshis()

	expFeesPaid, err := tx.EstimateFeesPaid(fees)
	if err != nil {
		return 0, err
	}

	if totalInputSatoshis > totalOutputSatoshis+expFeesPaid.TotalFeePaid {
		return 0, nil
	}

	return totalOutputSatoshis + expFeesPaid.TotalFeePaid - totalInputSatoshis, nil
}

// TxIDBytes returns the transaction ID of the transaction as bytes
// (which is also the transaction hash).
func (tx *Tx) TxIDBytes() []byte {
	return ReverseBytes(crypto.Sha256d(tx.Bytes()))
}
