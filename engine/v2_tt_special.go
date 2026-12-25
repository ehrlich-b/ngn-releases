package engine

// moveIsPseudoLegal rejects castling, double pawn pushes, promotions and en passant, so the picker used to leave a TT
// move of those kinds to its ordinary place in the move list: behind every capture, reduced like any late move, and
// never tried at all once a node skipped its quiet stage. V2_TTSpecial checks those moves too.
func v2TTMovePlayable(pos *Position, move Move) bool {
	return moveIsPseudoLegal(pos, move) || (v2TTSpecial != 0 && specialMoveIsPseudoLegal(pos, move))
}

// specialMoveIsPseudoLegal reports whether a castling, double-push, promotion or en-passant move is one the generator
// would produce here. King safety, including the castling path, is left to the move loop.
func specialMoveIsPseudoLegal(pos *Position, move Move) bool {
	mover, from, to := move.MovingPiece(), move.Source(), move.Destination()
	board := &pos.Board
	if mover == NoPiece || mover.Color() != pos.Turn() || board.PieceAt(from) != mover {
		return false
	}
	if move.IsCastle() {
		if mover.Type() != King {
			return false
		}
		var castles [2]Move
		for _, castle := range castles[:generateCastlesIntoBuffer(pos, mover, from, castles[:])] {
			if castle == move {
				return true
			}
		}
		return false
	}
	if mover.Type() != Pawn {
		return false
	}
	forward, start, last, attacks := Square(8), Rank2, Rank8, v2PawnAttacks(SquareMask[from], White)
	if mover.Color() == Black {
		forward, start, last, attacks = -8, Rank7, Rank1, v2PawnAttacks(SquareMask[from], Black)
	}
	victim, captured := board.PieceAt(to), move.CapturedPiece()
	if move.IsEnPassant() {
		return to == pos.EnPassant && attacks&SquareMask[to] != 0 && victim == NoPiece &&
			captured == GetPiece(Pawn, mover.Color().Other()) && board.PieceAt(enPassantVictimSquare(move)) == captured
	}
	if move.PromoType() != NoType {
		if to.Rank() != last || victim != captured {
			return false
		}
		if captured == NoPiece {
			return to == from+forward
		}
		return captured.Color() != mover.Color() && attacks&SquareMask[to] != 0
	}
	return captured == NoPiece && victim == NoPiece && from.Rank() == start && to == from+2*forward &&
		board.PieceAt(from+forward) == NoPiece
}
