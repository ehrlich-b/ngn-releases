package engine

import "math/bits"

// Search v2 make and unmake, and the check and pin information a node computes once for all of its moves.

// v2Line[a][b] is the whole rank, file or diagonal through two aligned squares, empty if they are not aligned.
// v2Between[a][b] is the squares strictly between them.
var v2Line, v2Between [64][64]uint64

func init() {
	for a := 0; a < 64; a++ {
		for b := 0; b < 64; b++ {
			if a == b {
				continue
			}
			ab := uint64(1)<<a | uint64(1)<<b
			if GetRookAttacks(a, 0)&(1<<b) != 0 {
				v2Line[a][b] = GetRookAttacks(a, 0)&GetRookAttacks(b, 0) | ab
				v2Between[a][b] = GetRookAttacks(a, 1<<b) & GetRookAttacks(b, 1<<a)
			} else if GetBishopAttacks(a, 0)&(1<<b) != 0 {
				v2Line[a][b] = GetBishopAttacks(a, 0)&GetBishopAttacks(b, 0) | ab
				v2Between[a][b] = GetBishopAttacks(a, 1<<b) & GetBishopAttacks(b, 1<<a)
			}
		}
	}
}

// v2CheckInfo describes one position for its side to move.
type v2CheckInfo struct {
	checks    [8]uint64 // by piece type: squares from which our piece of that type attacks their king
	discover  uint64    // our pieces whose departure from the line uncovers a check
	pinned    uint64    // our pieces pinned to our king
	their     int       // their king's square
	our       int
	haveKings bool
}

// v2SoleBlockers returns the pieces of mask that alone separate king from one of the sliders aimed at it.
func v2SoleBlockers(king int, straight, diagonal, occupied, mask uint64) uint64 {
	var out uint64
	for snipers := GetRookAttacks(king, 0)&straight | GetBishopAttacks(king, 0)&diagonal; snipers != 0; snipers &= snipers - 1 {
		between := v2Between[king][bits.TrailingZeros64(snipers)&63] & occupied
		if between&(between-1) == 0 {
			out |= between & mask
		}
	}
	return out
}

func (ci *v2CheckInfo) set(pos *Position) {
	b := &pos.Board
	us := pos.Turn()
	var ourBase, theirBase Piece = 0, 6
	if us == Black {
		ourBase, theirBase = 6, 0
	}
	ourKing, theirKing := b.pieces[ourBase+WhiteKing], b.pieces[theirBase+WhiteKing]
	ci.haveKings = ourKing != 0 && theirKing != 0
	if !ci.haveKings {
		return
	}
	their, our := bits.TrailingZeros64(theirKing)&63, bits.TrailingZeros64(ourKing)&63
	ci.their, ci.our = their, our
	ours := b.occupiedByColor[us&1]
	occupied := b.occupiedByColor[White] | b.occupiedByColor[Black]
	diag, straight := GetBishopAttacks(their, occupied), GetRookAttacks(their, occupied)
	pawns := WhitePawnAttackers[their]
	if us == Black {
		pawns = BlackPawnAttackers[their]
	}
	ci.checks = [8]uint64{Pawn: pawns, Knight: KnightAttacks[their], Bishop: diag, Rook: straight, Queen: diag | straight, King: KingAttacks[their]}
	queens := b.pieces[ourBase+WhiteQueen]
	ci.discover = v2SoleBlockers(their, b.pieces[ourBase+WhiteRook]|queens, b.pieces[ourBase+WhiteBishop]|queens, occupied, ours)
	queens = b.pieces[theirBase+WhiteQueen]
	ci.pinned = v2SoleBlockers(our, b.pieces[theirBase+WhiteRook]|queens, b.pieces[theirBase+WhiteBishop]|queens, occupied, ours)
}

// v2Ordinary reports a move that changes only its source and destination: no castle, en passant or promotion.
func v2OrdinaryMove(m Move) bool {
	return m.Tag()&(KingSideCastle|QueenSideCastle|EnPassant) == 0 && m.PromoType() == NoType
}

// givesCheck equals wave2GivesCheck for a pseudo-legal move of the position ci was set from.
func (ci *v2CheckInfo) givesCheck(board *Bitboard, m Move) bool {
	if !v2OrdinaryMove(m) || !ci.haveKings {
		return wave2GivesCheck(board, m)
	}
	from, to := int(m.Source())&63, int(m.Destination())&63
	pt := int(m.MovingPiece())
	if pt > 6 {
		pt -= 6
	}
	if ci.checks[pt&7]>>to&1 != 0 {
		return true
	}
	return ci.discover>>from&1 != 0 && v2Line[ci.their][from]>>to&1 == 0
}

// v2Undo is what unmakeSearchMove restores beyond the board.
type v2Undo struct {
	hash  uint64
	ep    Square
	tag   PositionState
	clock uint8
}

// relocate applies or reverses the board part of an ordinary move.
func (b *Bitboard) v2Relocate(m Move, undo bool) {
	from, to := int(m.Source())&63, int(m.Destination())&63
	piece, captured := m.MovingPiece()&15, m.CapturedPiece()&15
	both := uint64(1)<<from | uint64(1)<<to
	color := int(White)
	if piece > WhiteKing {
		color = int(Black)
	}
	b.pieces[piece] ^= both
	b.occupiedByColor[color] ^= both
	if !undo {
		b.mailbox[from], b.mailbox[to] = NoPiece, piece
		if captured != NoPiece {
			b.pieces[captured] &^= 1 << to
			b.occupiedByColor[color^1] &^= 1 << to
			b.accPhase -= piecePhaseInc[captured]
		}
		return
	}
	b.mailbox[from], b.mailbox[to] = piece, captured
	if captured != NoPiece {
		b.pieces[captured] |= 1 << to
		b.occupiedByColor[color^1] |= 1 << to
		b.accPhase += piecePhaseInc[captured]
	}
}

// makeV2Move makes a pseudo-legal move whose castling path, if any, the caller has checked. ci must describe the
// position and inCheck its check flag. It reports whether the move gives check, and false for ok if the move leaves
// the mover's king attacked, in which case the position is unchanged.
func (position *Position) makeV2Move(m Move, ci *v2CheckInfo, inCheck bool) (undo v2Undo, check, ok bool) {
	if position.hash == 0 {
		position.ensureEnPassantHash()
		position.Hash()
	}
	undo = v2Undo{position.hash, position.EnPassant, position.Tag, position.HalfMoveClock}
	if !v2OrdinaryMove(m) || !ci.haveKings {
		if _, _, _, legal := position.makeSearchMove(m); !legal {
			return undo, false, false
		}
		return undo, position.IsInCheck(), true
	}
	board := &position.Board
	from, to := int(m.Source())&63, int(m.Destination())&63
	piece, captured := m.MovingPiece()&15, m.CapturedPiece()&15
	mover := position.Side
	king := piece == WhiteKing || piece == BlackKing
	if king || inCheck {
		check = ci.givesCheck(board, m)
		board.v2Relocate(m, false)
		if isInCheck(position, mover) {
			board.v2Relocate(m, true)
			return undo, false, false
		}
	} else {
		if ci.pinned>>from&1 != 0 && v2Line[ci.our][from]>>to&1 == 0 {
			return undo, false, false
		}
		check = ci.givesCheck(board, m)
		board.v2Relocate(m, false)
	}

	pawn := piece == WhitePawn || piece == BlackPawn
	if pawn || captured != NoPiece {
		position.HalfMoveClock = 0
	} else {
		position.HalfMoveClock++
	}
	if position.Tag&CASTLING_FLAG != 0 {
		position.clearCastlingRightsForMove(m)
	}
	position.ToggleTurn()
	hash := position.hash ^ whiteSideKey
	if pawn && (to-from == 16 || from-to == 16) {
		position.updateEnPassantAfterMove(m)
		if position.Tag&enPassantHash != 0 {
			hash ^= epTargetKey(position.EnPassant, position.Side)
		}
	} else {
		position.EnPassant = NoSquare
		position.Tag &^= enPassantHash
	}
	position.Tag &^= InCheck
	if check {
		position.Tag |= InCheck
	}
	if changed := (undo.tag ^ position.Tag) & CASTLING_FLAG; changed != 0 {
		for i := 0; i < 4; i++ {
			if changed&(1<<i) != 0 {
				hash ^= castlingKeys[i]
			}
		}
	}
	if undo.tag&enPassantHash != 0 {
		hash ^= epTargetKey(undo.ep, mover)
	}
	hash ^= occupantKeys[from][piece] ^ occupantKeys[to][piece]
	if captured != NoPiece {
		hash ^= occupantKeys[to][captured]
	}
	position.hash = hash
	return undo, check, true
}

// unmakeV2Move reverses makeV2Move.
func (position *Position) unmakeV2Move(m Move, undo v2Undo) {
	position.ToggleTurn()
	if v2OrdinaryMove(m) {
		position.Board.v2Relocate(m, true)
	} else {
		position.undoMoveBoard(m, position.Turn())
	}
	position.Tag, position.EnPassant, position.HalfMoveClock, position.hash = undo.tag, undo.ep, undo.clock, undo.hash
}
