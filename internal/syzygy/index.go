/*
Copyright (c) 2013-2018 Ronald de Man
Copyright (c) 2015 basil00
Modifications Copyright (c) 2016-2024 by Jon Dart

Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
*/

package syzygy

var offDiag = [64]int{
	0, -1, -1, -1, -1, -1, -1, -1,
	1, 0, -1, -1, -1, -1, -1, -1,
	1, 1, 0, -1, -1, -1, -1, -1,
	1, 1, 1, 0, -1, -1, -1, -1,
	1, 1, 1, 1, 0, -1, -1, -1,
	1, 1, 1, 1, 1, 0, -1, -1,
	1, 1, 1, 1, 1, 1, 0, -1,
	1, 1, 1, 1, 1, 1, 1, 0,
}

var triangle = [64]int{
	6, 0, 1, 2, 2, 1, 0, 6,
	0, 7, 3, 4, 4, 3, 7, 0,
	1, 3, 8, 5, 5, 8, 3, 1,
	2, 4, 5, 9, 9, 5, 4, 2,
	2, 4, 5, 9, 9, 5, 4, 2,
	1, 3, 8, 5, 5, 8, 3, 1,
	0, 7, 3, 4, 4, 3, 7, 0,
	6, 0, 1, 2, 2, 1, 0, 6,
}

var flipDiag = [64]int{
	0, 8, 16, 24, 32, 40, 48, 56,
	1, 9, 17, 25, 33, 41, 49, 57,
	2, 10, 18, 26, 34, 42, 50, 58,
	3, 11, 19, 27, 35, 43, 51, 59,
	4, 12, 20, 28, 36, 44, 52, 60,
	5, 13, 21, 29, 37, 45, 53, 61,
	6, 14, 22, 30, 38, 46, 54, 62,
	7, 15, 23, 31, 39, 47, 55, 63,
}

var lower = [64]int{
	28, 0, 1, 2, 3, 4, 5, 6,
	0, 29, 7, 8, 9, 10, 11, 12,
	1, 7, 30, 13, 14, 15, 16, 17,
	2, 8, 13, 31, 18, 19, 20, 21,
	3, 9, 14, 18, 32, 22, 23, 24,
	4, 10, 15, 19, 22, 33, 25, 26,
	5, 11, 16, 20, 23, 25, 34, 27,
	6, 12, 17, 21, 24, 26, 27, 35,
}

var diag = [64]int{
	0, 0, 0, 0, 0, 0, 0, 8,
	0, 1, 0, 0, 0, 0, 9, 0,
	0, 0, 2, 0, 0, 10, 0, 0,
	0, 0, 0, 3, 11, 0, 0, 0,
	0, 0, 0, 12, 4, 0, 0, 0,
	0, 0, 13, 0, 0, 5, 0, 0,
	0, 14, 0, 0, 0, 0, 6, 0,
	15, 0, 0, 0, 0, 0, 0, 7,
}

var flap = [2][64]int{
	{0, 0, 0, 0, 0, 0, 0, 0,
		0, 6, 12, 18, 18, 12, 6, 0,
		1, 7, 13, 19, 19, 13, 7, 1,
		2, 8, 14, 20, 20, 14, 8, 2,
		3, 9, 15, 21, 21, 15, 9, 3,
		4, 10, 16, 22, 22, 16, 10, 4,
		5, 11, 17, 23, 23, 17, 11, 5,
		0, 0, 0, 0, 0, 0, 0, 0},
	{0, 0, 0, 0, 0, 0, 0, 0,
		0, 1, 2, 3, 3, 2, 1, 0,
		4, 5, 6, 7, 7, 6, 5, 4,
		8, 9, 10, 11, 11, 10, 9, 8,
		12, 13, 14, 15, 15, 14, 13, 12,
		16, 17, 18, 19, 19, 18, 17, 16,
		20, 21, 22, 23, 23, 22, 21, 20,
		0, 0, 0, 0, 0, 0, 0, 0},
}

var pawnTwist = [2][64]int{
	{0, 0, 0, 0, 0, 0, 0, 0,
		47, 35, 23, 11, 10, 22, 34, 46,
		45, 33, 21, 9, 8, 20, 32, 44,
		43, 31, 19, 7, 6, 18, 30, 42,
		41, 29, 17, 5, 4, 16, 28, 40,
		39, 27, 15, 3, 2, 14, 26, 38,
		37, 25, 13, 1, 0, 12, 24, 36,
		0, 0, 0, 0, 0, 0, 0, 0},
	{0, 0, 0, 0, 0, 0, 0, 0,
		47, 45, 43, 41, 40, 42, 44, 46,
		39, 37, 35, 33, 32, 34, 36, 38,
		31, 29, 27, 25, 24, 26, 28, 30,
		23, 21, 19, 17, 16, 18, 20, 22,
		15, 13, 11, 9, 8, 10, 12, 14,
		7, 5, 3, 1, 0, 2, 4, 6,
		0, 0, 0, 0, 0, 0, 0, 0},
}

var kingPairIndex = [10][64]int{
	{-1, -1, -1, 0, 1, 2, 3, 4,
		-1, -1, -1, 5, 6, 7, 8, 9,
		10, 11, 12, 13, 14, 15, 16, 17,
		18, 19, 20, 21, 22, 23, 24, 25,
		26, 27, 28, 29, 30, 31, 32, 33,
		34, 35, 36, 37, 38, 39, 40, 41,
		42, 43, 44, 45, 46, 47, 48, 49,
		50, 51, 52, 53, 54, 55, 56, 57},
	{58, -1, -1, -1, 59, 60, 61, 62,
		63, -1, -1, -1, 64, 65, 66, 67,
		68, 69, 70, 71, 72, 73, 74, 75,
		76, 77, 78, 79, 80, 81, 82, 83,
		84, 85, 86, 87, 88, 89, 90, 91,
		92, 93, 94, 95, 96, 97, 98, 99,
		100, 101, 102, 103, 104, 105, 106, 107,
		108, 109, 110, 111, 112, 113, 114, 115},
	{116, 117, -1, -1, -1, 118, 119, 120,
		121, 122, -1, -1, -1, 123, 124, 125,
		126, 127, 128, 129, 130, 131, 132, 133,
		134, 135, 136, 137, 138, 139, 140, 141,
		142, 143, 144, 145, 146, 147, 148, 149,
		150, 151, 152, 153, 154, 155, 156, 157,
		158, 159, 160, 161, 162, 163, 164, 165,
		166, 167, 168, 169, 170, 171, 172, 173},
	{174, -1, -1, -1, 175, 176, 177, 178,
		179, -1, -1, -1, 180, 181, 182, 183,
		184, -1, -1, -1, 185, 186, 187, 188,
		189, 190, 191, 192, 193, 194, 195, 196,
		197, 198, 199, 200, 201, 202, 203, 204,
		205, 206, 207, 208, 209, 210, 211, 212,
		213, 214, 215, 216, 217, 218, 219, 220,
		221, 222, 223, 224, 225, 226, 227, 228},
	{229, 230, -1, -1, -1, 231, 232, 233,
		234, 235, -1, -1, -1, 236, 237, 238,
		239, 240, -1, -1, -1, 241, 242, 243,
		244, 245, 246, 247, 248, 249, 250, 251,
		252, 253, 254, 255, 256, 257, 258, 259,
		260, 261, 262, 263, 264, 265, 266, 267,
		268, 269, 270, 271, 272, 273, 274, 275,
		276, 277, 278, 279, 280, 281, 282, 283},
	{284, 285, 286, 287, 288, 289, 290, 291,
		292, 293, -1, -1, -1, 294, 295, 296,
		297, 298, -1, -1, -1, 299, 300, 301,
		302, 303, -1, -1, -1, 304, 305, 306,
		307, 308, 309, 310, 311, 312, 313, 314,
		315, 316, 317, 318, 319, 320, 321, 322,
		323, 324, 325, 326, 327, 328, 329, 330,
		331, 332, 333, 334, 335, 336, 337, 338},
	{-1, -1, 339, 340, 341, 342, 343, 344,
		-1, -1, 345, 346, 347, 348, 349, 350,
		-1, -1, 441, 351, 352, 353, 354, 355,
		-1, -1, -1, 442, 356, 357, 358, 359,
		-1, -1, -1, -1, 443, 360, 361, 362,
		-1, -1, -1, -1, -1, 444, 363, 364,
		-1, -1, -1, -1, -1, -1, 445, 365,
		-1, -1, -1, -1, -1, -1, -1, 446},
	{-1, -1, -1, 366, 367, 368, 369, 370,
		-1, -1, -1, 371, 372, 373, 374, 375,
		-1, -1, -1, 376, 377, 378, 379, 380,
		-1, -1, -1, 447, 381, 382, 383, 384,
		-1, -1, -1, -1, 448, 385, 386, 387,
		-1, -1, -1, -1, -1, 449, 388, 389,
		-1, -1, -1, -1, -1, -1, 450, 390,
		-1, -1, -1, -1, -1, -1, -1, 451},
	{452, 391, 392, 393, 394, 395, 396, 397,
		-1, -1, -1, -1, 398, 399, 400, 401,
		-1, -1, -1, -1, 402, 403, 404, 405,
		-1, -1, -1, -1, 406, 407, 408, 409,
		-1, -1, -1, -1, 453, 410, 411, 412,
		-1, -1, -1, -1, -1, 454, 413, 414,
		-1, -1, -1, -1, -1, -1, 455, 415,
		-1, -1, -1, -1, -1, -1, -1, 456},
	{457, 416, 417, 418, 419, 420, 421, 422,
		-1, 458, 423, 424, 425, 426, 427, 428,
		-1, -1, -1, -1, -1, 429, 430, 431,
		-1, -1, -1, -1, -1, 432, 433, 434,
		-1, -1, -1, -1, -1, 435, 436, 437,
		-1, -1, -1, -1, -1, 459, 438, 439,
		-1, -1, -1, -1, -1, -1, 460, 440,
		-1, -1, -1, -1, -1, -1, -1, 461},
}

var fileToFile = [8]int{0, 1, 2, 3, 3, 2, 1, 0}

var wdlToMap = [5]int{1, 3, 0, 2, 0}

var paFlags = [5]byte{8, 0, 0, 0, 4}

var binomial [7][64]int64
var pawnIndex [6][24]int64
var pawnFactor [6][4]int64

func init() {
	for n := 0; n < 64; n++ {
		binomial[0][n] = 1
		for k := 1; k <= n && k < len(binomial); k++ {
			binomial[k][n] = binomial[k-1][n] * int64(n-k+1) / int64(k)
		}
	}
	for k := range pawnIndex {
		for file := range pawnFactor[k] {
			var count int64
			for rank := 0; rank < 6; rank++ {
				pawnIndex[k][6*file+rank] = count
				count += binomial[k][pawnTwist[0][8*(rank+1)+file]]
			}
			pawnFactor[k][file] = count
		}
	}
}

const maxPieces = 7

type encoding struct {
	pieces [maxPieces]int
	norm   [maxPieces]int
	factor [maxPieces]int64
	count  int64
	pairs  pairs
}

func (e *entry) encoding(header []byte, shift, file int) (encoding, bool) {
	var enc encoding
	lead := 3
	if e.kingsOnly {
		lead = 2
	}
	if e.pawns[0] != 0 {
		lead = e.pawns[0]
	}
	k, order, order2, prefix := lead, int(header[0]>>shift&15), 15, 1
	enc.norm[0] = lead
	if e.pawns[1] != 0 {
		order2, prefix = int(header[1]>>shift&15), 2
		if order2 == 15 || order2 == order {
			return enc, false
		}
		enc.norm[k] = e.pawns[1]
		k += e.pawns[1]
	}
	var material materialKey
	for i, b := range header[prefix:] {
		code := int(b >> shift & 15)
		if code&7 < Pawn || code&7 > King {
			return enc, false
		}
		enc.pieces[i] = code
		material[code]++
	}
	if material != e.key && material != e.key.flip() {
		return enc, false
	}
	if e.pawns[0] != 0 {
		code := enc.pieces[0]
		if code&7 != Pawn || int(material[code]) != lead || int(material[code^8]) != e.pawns[1] {
			return enc, false
		}
		for i := 0; i < k; i++ {
			expected := code
			if i >= lead {
				expected ^= 8
			}
			if enc.pieces[i] != expected {
				return enc, false
			}
		}
	}
	if e.pawns[0] == 0 {
		for _, code := range enc.pieces[:k] {
			if material[code] != 1 || (e.kingsOnly && code&7 != King) {
				return enc, false
			}
		}
	}
	for i := k; i < e.count; {
		end := i + 1
		for end < e.count && enc.pieces[end] == enc.pieces[i] {
			end++
		}
		if end-i != int(material[enc.pieces[i]]) {
			return enc, false
		}
		enc.norm[i] = end - i
		i = end
	}
	if order == 15 {
		return enc, false
	}
	n, f := 64-k, int64(1)
	for i := 0; k < e.count || i <= order || (order2 != 15 && i <= order2); i++ {
		switch {
		case i == order:
			enc.factor[0] = f
			switch {
			case e.pawns[0] != 0:
				f *= pawnFactor[lead-1][file]
			case e.kingsOnly:
				f *= 462
			default:
				f *= 31332
			}
		case i == order2:
			enc.factor[lead] = f
			f *= binomial[e.pawns[1]][48-lead]
		case k < e.count:
			group := enc.norm[k]
			enc.factor[k] = f
			f *= binomial[group][n]
			n -= group
			k += group
		default:
			return enc, false
		}
	}
	enc.count = f
	return enc, true
}

func (e *entry) leadingPawn(squares []int) int {
	for i := 1; i < e.pawns[0]; i++ {
		if flap[0][squares[i]] < flap[0][squares[0]] {
			squares[0], squares[i] = squares[i], squares[0]
		}
	}
	return fileToFile[squares[0]&7]
}

func less(a, b int) int {
	if a < b {
		return 1
	}
	return 0
}

func (e *entry) index(squares []int, enc *encoding) int64 {
	var index int64
	if squares[0]&4 != 0 {
		for i := range squares {
			squares[i] ^= 7
		}
	}
	k := enc.norm[0]
	if e.pawns[0] == 0 {
		if squares[0]&32 != 0 {
			for i := range squares {
				squares[i] ^= 56
			}
		}
		for _, sq := range squares[:k] {
			if offDiag[sq] != 0 {
				if offDiag[sq] > 0 {
					for j := range squares {
						squares[j] = flipDiag[squares[j]]
					}
				}
				break
			}
		}
		a, b := squares[0], squares[1]
		if e.kingsOnly {
			i := kingPairIndex[triangle[a]][b]
			if i < 0 {
				return -1
			}
			index = int64(i)
		} else {
			c := squares[2]
			s1, s2 := less(a, b), less(a, c)+less(b, c)
			switch {
			case offDiag[a] != 0:
				index = int64(triangle[a]*63*62 + (b-s1)*62 + c - s2)
			case offDiag[b] != 0:
				index = int64(6*63*62 + diag[a]*28*62 + lower[b]*62 + c - s2)
			case offDiag[c] != 0:
				index = int64(6*63*62 + 4*28*62 + diag[a]*7*28 + (diag[b]-s1)*28 + lower[c])
			default:
				index = int64(6*63*62 + 4*28*62 + 4*7*28 + diag[a]*7*6 + (diag[b]-s1)*6 + diag[c] - s2)
			}
		}
	} else {
		for i := 1; i < k; i++ {
			for j := i + 1; j < k; j++ {
				if pawnTwist[0][squares[i]] < pawnTwist[0][squares[j]] {
					squares[i], squares[j] = squares[j], squares[i]
				}
			}
		}
		index = pawnIndex[k-1][flap[0][squares[0]]]
		for i := 1; i < k; i++ {
			index += binomial[k-i][pawnTwist[0][squares[i]]]
		}
	}
	index *= enc.factor[0]

	// Each remaining group is ranked among the unoccupied squares.
	for k < len(squares) {
		end := k + enc.norm[k]
		for i := k; i < end; i++ {
			for j := i + 1; j < end; j++ {
				if squares[i] > squares[j] {
					squares[i], squares[j] = squares[j], squares[i]
				}
			}
		}
		var group int64
		for i := k; i < end; i++ {
			n := squares[i]
			for _, prior := range squares[:k] {
				n -= less(prior, squares[i])
			}
			if k == e.pawns[0] && e.pawns[1] != 0 {
				n -= 8
			}
			if n < 0 {
				return -1
			}
			group += binomial[i-k+1][n]
		}
		index += group * enc.factor[k]
		k = end
	}
	return index
}
