// Package binpack decodes compressed BINP streams using NGN's position layer.
package binpack

import (
	"encoding/binary"
	"fmt"
	"io"
	"math/bits"
	"strings"

	"github.com/ehrlich-b/ngn/engine"
	"github.com/ehrlich-b/ngn/internal/ngnp"
)

type Entry struct {
	Position    *engine.Position
	Move        engine.Move
	Score       int16 // side-to-move; units are a source contract, not a format property
	Result      int   // side-to-move -1,0,+1
	Ply         uint16
	Chain       string // byte identity, never a claimed original game ID
	Index       int
	ChainLength int
}

func signed(n uint16) int16 {
	if n&1 != 0 {
		return int16(-int(n/2) - 1)
	}
	return int16(n / 2)
}

type bitReader struct {
	data []byte
	bit  int
}

func (b *bitReader) read(n int) (uint16, error) {
	if n < 0 || n > 16 || b.bit+n > len(b.data)*8 {
		return 0, fmt.Errorf("truncated bitstream at bit %d", b.bit)
	}
	var v uint16
	for i := 0; i < n; i++ {
		v = v<<1 | uint16((b.data[b.bit/8]>>uint(7-b.bit%8))&1)
		b.bit++
	}
	return v, nil
}
func (b *bitReader) choice(n int) (int, error) {
	if n < 1 {
		return 0, fmt.Errorf("empty move alphabet")
	}
	v, e := b.read(bits.Len(uint(n - 1)))
	if e != nil {
		return 0, e
	}
	if int(v) >= n {
		return 0, fmt.Errorf("move index %d exceeds %d", v, n)
	}
	return int(v), nil
}
func (b *bitReader) delta() (int16, error) {
	var v uint16
	for shift := 0; shift < 16; shift += 4 {
		x, e := b.read(5)
		if e != nil {
			return 0, e
		}
		v |= (x & 15) << uint(shift)
		if x&16 == 0 {
			return signed(v), nil
		}
	}
	return 0, fmt.Errorf("score VLE exceeds 16 bits")
}

func unpack(data []byte) (*engine.Position, error) {
	if len(data) < 24 {
		return nil, io.ErrUnexpectedEOF
	}
	occ := binary.BigEndian.Uint64(data)
	if bits.OnesCount64(occ) > 32 {
		return nil, fmt.Errorf("more than 32 pieces")
	}
	p := &engine.Position{Side: engine.White, EnPassant: engine.NoSquare}
	kings := [2]int{}
	ep := false
	for i := 0; occ != 0; i++ {
		s := engine.Square(bits.TrailingZeros64(occ))
		occ &= occ - 1
		n := (data[8+i/2] >> uint(4*(i%2))) & 15
		var piece engine.Piece
		switch {
		case n < 12:
			piece = engine.GetPiece(engine.PieceType(n/2+1), engine.White)
			if n%2 == 1 {
				piece = engine.GetPiece(engine.PieceType(n/2+1), engine.Black)
			}
		case n == 12:
			if ep || (s/8 != 3 && s/8 != 4) {
				return nil, fmt.Errorf("invalid EP pawn")
			}
			ep = true
			piece = engine.WhitePawn
			p.EnPassant = s - 8
			if s/8 == 4 {
				piece = engine.BlackPawn
				p.EnPassant = s + 8
			}
		case n == 13 || n == 14:
			table := map[engine.Square]engine.PositionState{engine.A1: engine.WhiteCanCastleQueenSide, engine.H1: engine.WhiteCanCastleKingSide, engine.A8: engine.BlackCanCastleQueenSide, engine.H8: engine.BlackCanCastleKingSide}
			tag, ok := table[s]
			if !ok || (n == 13 && s/8 != 0) || (n == 14 && s/8 != 7) {
				return nil, fmt.Errorf("invalid castling rook")
			}
			p.Tag |= tag
			piece = engine.WhiteRook
			if n == 14 {
				piece = engine.BlackRook
			}
		case n == 15:
			piece = engine.BlackKing
			p.Side = engine.Black
		}
		if piece == engine.WhiteKing {
			kings[0]++
		}
		if piece == engine.BlackKing {
			kings[1]++
		}
		if piece.Type() == engine.Pawn && (s/8 == 0 || s/8 == 7) {
			return nil, fmt.Errorf("pawn on back rank")
		}
		p.Board.UpdateSquare(s, piece, engine.NoPiece)
	}
	if kings != [2]int{1, 1} {
		return nil, fmt.Errorf("invalid kings")
	}
	if engine.IsInCheckDirect(p, p.Turn().Other()) {
		return nil, fmt.Errorf("nonmoving king in check")
	}
	if engine.IsInCheckDirect(p, p.Turn()) {
		p.SetTag(engine.InCheck)
	}
	return p, nil
}

// destinations uses geometric pseudo-moves: pins, check and blocked castles do
// not change the compressed alphabet. Legality is checked after decoding.
func destinations(from engine.Square, kind engine.PieceType, turn engine.Color, ours, theirs uint64, ep engine.Square) uint64 {
	occupied := ours | theirs
	switch kind {
	case engine.Pawn:
		forward, start := engine.Square(8), engine.Rank2
		if turn == engine.Black {
			forward, start = -8, engine.Rank7
		}
		push := from + forward
		captures := theirs
		if ep != engine.NoSquare {
			captures |= engine.SquareMask[ep]
		}
		var targets uint64
		if from.File() != engine.FileA {
			targets |= engine.SquareMask[push-1] & captures
		}
		if from.File() != engine.FileH {
			targets |= engine.SquareMask[push+1] & captures
		}
		if square := engine.SquareMask[push]; occupied&square == 0 {
			targets |= square
			if from.Rank() == start {
				targets |= engine.SquareMask[push+forward] &^ occupied
			}
		}
		return targets
	case engine.Knight:
		return engine.KnightAttacks[from] &^ ours
	case engine.Bishop:
		return engine.GetBishopAttacks(int(from), occupied) &^ ours
	case engine.Rook:
		return engine.GetRookAttacks(int(from), occupied) &^ ours
	case engine.Queen:
		return engine.GetQueenAttacks(int(from), occupied) &^ ours
	case engine.King:
		return engine.KingAttacks[from] &^ ours
	}
	return 0
}

func nthSquare(squares uint64, index int) engine.Square {
	for ; index > 0; index-- {
		squares &= squares - 1
	}
	return engine.Square(bits.TrailingZeros64(squares))
}

func abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
func sign(n int) int {
	if n < 0 {
		return -1
	}
	if n > 0 {
		return 1
	}
	return 0
}
func move(p *engine.Position, from, to engine.Square, kind int, promo int) (engine.Move, error) {
	piece := p.Board.PieceAt(from)
	captured := p.Board.PieceAt(to)
	tag := engine.MoveTag(0)
	promotion := engine.NoType
	if kind == 2 {
		if to%8 == 0 {
			to += 2
			tag = engine.QueenSideCastle
		} else if to%8 == 7 {
			to--
			tag = engine.KingSideCastle
		} else {
			return 0, fmt.Errorf("invalid castle destination")
		}
		captured = engine.NoPiece
	}
	if kind == 1 {
		promotion = engine.PieceType(int(engine.Knight) + promo)
	}
	if kind == 3 {
		tag |= engine.EnPassant
		captured = engine.GetPiece(engine.Pawn, p.Turn().Other())
	}
	if captured != engine.NoPiece {
		tag |= engine.Capture
	}
	m := engine.NewMove(from, to, piece, captured, promotion, tag)
	if !engine.IsLegalMove(p, m) {
		return 0, fmt.Errorf("illegal decoded move %s from %s", m.ToString(), engine.GenerateFEN(p))
	}
	return m, nil
}
func nextMove(b *bitReader, p *engine.Position) (engine.Move, error) {
	ours, theirs := p.Board.WhiteOccupancy(), p.Board.BlackOccupancy()
	if p.Turn() == engine.Black {
		ours, theirs = theirs, ours
	}
	i, err := b.choice(bits.OnesCount64(ours))
	if err != nil {
		return 0, err
	}
	from := nthSquare(ours, i)
	kind := p.Board.PieceAt(from).Type()
	ep := p.EnPassant
	if kind == engine.Pawn && ep != engine.NoSquare && !p.HasLegalEnPassant() {
		// BINP replay keeps a double-push EP target only if at least one
		// capture is legal. NGN's raw target also includes pinned pawns.
		ep = engine.NoSquare
	}
	d := destinations(from, kind, p.Turn(), ours, theirs, ep)
	n := bits.OnesCount64(d)
	castles := [2]engine.Square{}
	nCastles := 0
	if kind == engine.King {
		base := engine.A1
		q, k := engine.WhiteCanCastleQueenSide, engine.WhiteCanCastleKingSide
		if p.Turn() == engine.Black {
			base = engine.A8
			q, k = engine.BlackCanCastleQueenSide, engine.BlackCanCastleKingSide
		}
		if p.HasTag(q) {
			castles[nCastles] = base
			nCastles++
		}
		if p.HasTag(k) {
			castles[nCastles] = base + 7
			nCastles++
		}
	}
	promotion := kind == engine.Pawn && (from.Rank() == engine.Rank2 && p.Turn() == engine.Black ||
		from.Rank() == engine.Rank7 && p.Turn() == engine.White)
	alphabet := n + nCastles
	if promotion {
		alphabet *= 4
	}
	j, err := b.choice(alphabet)
	if err != nil {
		return 0, err
	}
	if promotion {
		return move(p, from, nthSquare(d, j/4), 1, j%4)
	}
	if j >= n {
		return move(p, from, castles[j-n], 2, 0)
	}
	to := nthSquare(d, j)
	if kind == engine.Pawn && to == ep {
		return move(p, from, to, 3, 0)
	}
	return move(p, from, to, 0, 0)
}

// Decode stops exactly at limit entries (zero means all); a selected chain's
// declared length lets consumers exclude an incomplete final chain.
func Decode(r io.Reader, limit int, visit func(Entry) error) error {
	return decode(r, limit, false, visit)
}

// ReadChunk reads a complete independent BINP chunk. A clean end of stream
// returns io.EOF; a partial header or payload is an error.
func ReadChunk(r io.Reader, offset int64) ([]byte, error) {
	var header [8]byte
	n, err := io.ReadFull(r, header[:])
	if err == io.EOF && n == 0 {
		return nil, io.EOF
	}
	if err != nil {
		return nil, fmt.Errorf("chunk header at %d: %w", offset, err)
	}
	size := binary.LittleEndian.Uint32(header[4:])
	if string(header[:4]) != "BINP" || size == 0 || size > 64*1024*1024 {
		return nil, fmt.Errorf("invalid chunk header at %d", offset)
	}
	data := make([]byte, int(size))
	if _, err := io.ReadFull(r, data); err != nil {
		return nil, fmt.Errorf("chunk at %d: %w", offset, err)
	}
	return data, nil
}

// DecodeChunk visits entries from ReadChunk in their input order.
func DecodeChunk(data []byte, offset int64, visit func(Entry) error) error {
	emitted := 0
	return decodeChunk(data, offset, 0, false, &emitted, visit)
}

func decode(r io.Reader, limit int, finishChain bool, visit func(Entry) error) error {
	emitted := 0
	var offset int64
	for {
		data, err := ReadChunk(r, offset)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if err := decodeChunk(data, offset, limit, finishChain, &emitted, visit); err != nil {
			return err
		}
		if limit > 0 && emitted == limit {
			return nil
		}
		offset += 8 + int64(len(data))
	}
}

func decodeChunk(data []byte, offset int64, limit int, finishChain bool, emitted *int, visit func(Entry) error) error {
	for at := 0; at < len(data); {
		if len(data)-at < 34 {
			return fmt.Errorf("truncated stem at %d", offset+8+int64(at))
		}
		stem := data[at : at+34]
		p, e := unpack(stem)
		if e != nil {
			return e
		}
		packed := binary.BigEndian.Uint16(stem[24:])
		m, e := move(p, engine.Square(packed>>8&63), engine.Square(packed>>2&63), int(packed>>14), int(packed&3))
		if e != nil {
			return e
		}
		score := signed(binary.BigEndian.Uint16(stem[26:]))
		pr := binary.BigEndian.Uint16(stem[28:])
		ply := pr & 16383
		result := int(signed(pr >> 14))
		if result < -1 || result > 1 {
			return fmt.Errorf("invalid result")
		}
		clock := binary.BigEndian.Uint16(stem[30:])
		if clock > 255 {
			return fmt.Errorf("rule50 exceeds NGN capacity")
		}
		p.HalfMoveClock = uint8(clock)
		count := int(binary.BigEndian.Uint16(stem[32:]))
		chain := fmt.Sprintf("%d:%d", offset, at)
		at += 34
		b := bitReader{data: data[at:]}
		for i := 0; i <= count; i++ {
			if limit == 0 || *emitted < limit {
				if e = visit(Entry{p, m, score, result, ply, chain, i, count + 1}); e != nil {
					return e
				}
				*emitted++
			}
			if !finishChain && limit > 0 && *emitted == limit {
				return nil
			}
			if i < count {
				p.MakeMove(m)
				m, e = nextMove(&b, p)
				if e != nil {
					return fmt.Errorf("chain %s continuation %d: %w", chain, i+1, e)
				}
				delta, e := b.delta()
				if e != nil {
					return e
				}
				score = int16(-int32(score) + int32(delta))
				result = -result
				ply++
			}
		}
		if limit > 0 && *emitted == limit {
			return nil
		}
		at += (b.bit + 7) / 8
	}
	return nil
}

func FEN(e Entry) string {
	f := strings.Fields(engine.GenerateFEN(e.Position))
	f[5] = fmt.Sprint(int(e.Ply)/2 + 1)
	return strings.Join(f, " ")
}
func Probability(score int16) (float64, error) {
	if score < -32000 || score > 32000 {
		return 0, fmt.Errorf("invalid q score %d", score)
	}
	return (float64(score)/32000 + 1) / 2, nil
}

// QRecord applies White-relative storage without cp mate heuristics. Q endpoints
// are ordinary values. Board legality is still validated by NGNP at score zero.
func QRecord(e Entry) ([32]byte, error) {
	var raw [32]byte
	if _, err := Probability(e.Score); err != nil {
		return raw, err
	}
	score := int(e.Score)
	result := e.Result + 1
	if e.Position.Turn() == engine.Black {
		score = -score
		result = 2 - result
	}
	flags := uint8(0)
	if e.Move.IsCapture() {
		flags |= ngnp.FlagCapture
	}
	if e.Move.PromoType() != engine.NoType {
		flags |= ngnp.FlagPromotion
	}
	r, err := ngnp.FromPosition(e.Position, 0, ngnp.Result(result), e.Ply, flags)
	if err != nil {
		return raw, err
	}
	raw, err = ngnp.Encode(r)
	binary.LittleEndian.PutUint16(raw[24:26], uint16(int16(score)))
	return raw, err
}

// IsPseudoLegalQuiet checks the movement geometry of a decoded quiet move.
// Stem moves are stored directly, unlike continuations drawn from the alphabet.
func IsPseudoLegalQuiet(e Entry) bool {
	p, m := e.Position, e.Move
	ours, theirs := p.Board.WhiteOccupancy(), p.Board.BlackOccupancy()
	if p.Turn() == engine.Black {
		ours, theirs = theirs, ours
	}
	from, to := m.Source(), m.Destination()
	return m.MovingPiece() != engine.NoPiece && m.MovingPiece().Color() == p.Turn() &&
		(ours|theirs)&(uint64(1)<<to) == 0 &&
		destinations(from, m.MovingPiece().Type(), p.Turn(), ours, theirs, p.EnPassant)&(uint64(1)<<to) != 0
}
