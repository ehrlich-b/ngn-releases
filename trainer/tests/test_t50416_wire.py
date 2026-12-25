from pathlib import Path
import struct
import tempfile
import unittest
import zlib

import numpy as np
import torch

from trainer.export import export_bytes, export_state
from trainer.ngnp import encode_record, parse_fen
from trainer.ngp2_refeval import NGP2Network
from trainer.ngp2_wire import OUTPUT_Q, export_ngp2, quantize_t50416, scales
from trainer.quantization import fake_t50416
from trainer.t50416_checkpoint import check_state
from trainer.tests.test_t50416_decode import FIELDS, decode_t
from trainer.tests.test_t50416_training import model_t


@torch.no_grad()
def signed(h=64):
    model = model_t(h)
    for value in model.parameters():
        value.zero_()
    model.b1[0], model.b1[h//2] = 128/254, 1
    model.t50416_weights[168,0] = 126/254
    model.t50416_weights[25291,0] = -126/254
    model.psqt[2312,0] = -3/OUTPUT_Q
    (q1,_), (q2,_), (q3,_) = scales(model.kind,model.layout)
    a,b,c = model.head_weights
    a[0,0,0], a[0,15,0] = 64/q1, -1/q1
    b[0,0,0], b[0,1,16] = 64/q2, 64/q2
    c[0,0,0], c[0,0,1] = 64/q3, -64/q3
    model.head_biases[2][0,0] = 70/OUTPUT_Q
    model.skip_weight[0] = 65/64
    return model


def without_t(state):
    return {k:v for k,v in state.items() if not k.startswith("t50416")}


def offsets(h):
    t = 96 + 2*h*13777
    psqt = t + 50416*h
    stack = psqt + 393216
    return t, psqt, stack, stack + 8*(16*h+1256) + 4


def corruptions(data):
    h = struct.unpack_from("<I",data,8)[0]
    t, psqt, head, end = offsets(h)
    assert len(data)==end
    yield "truncated",data[:-1]
    yield "trailing",data+b"x"
    yield "damaged",data[:t]+bytes([data[t]^1])+data[t+1:]
    for name,offset,fmt,value in [
        ("magic",0,"B",88), ("unknown",4,"I",5), ("v3",4,"I",3), ("v2",4,"I",2),
        ("width",8,"I",65), ("size",8,"I",128), ("kings",12,"I",17), ("head",16,"I",1),
        ("psqt",20,"I",0), ("flags",24,"I",1), ("reserved",28,"I",1), ("map",32,"B",1),
        ("minus128",t,"b",-128), ("minus127",t,"b",-127), ("plus127",t,"b",127),
        ("l1",head,"i",2**31-1), ("l2",head+64+16*h,"i",2**31-1),
        ("l3",head+64+16*h+128+1024,"i",2**31-1),
        ("skip",head+64+16*h+128+1024+4,"i",2**31-1),
        ("psqt_overflow",psqt,"i",2**31-1)]:
        bad = bytearray(data)
        struct.pack_into("<"+fmt,bad,offset,value)
        if name == "skip":
            struct.pack_into("<i",bad,head+15*4,1<<20)
        struct.pack_into("<I",bad,len(bad)-4,zlib.crc32(memoryview(bad)[:-4]))
        yield name,bad


class Wire(unittest.TestCase):
    @torch.no_grad()
    def test_signed(self):
        m = signed()
        records = [encode_record(parse_fen(FIELDS[0]+" "+s+" - - 0 1"),0) for s in ("w","b")]
        features, stm, _, _, bucket = decode_t(torch.from_numpy(np.asarray(records).view(np.uint8).reshape(-1,32)))
        with tempfile.TemporaryDirectory() as tmp:
            p = Path(tmp,"test.nnue")
            state = m.state_dict()
            export_state(state,p)
            data = p.read_bytes()
            self.assertEqual(data,export_bytes(state))
            t,psqt,head,end = offsets(64)
            self.assertEqual(len(data),end)
            self.assertEqual(struct.unpack_from("<b",data,t+168*64)[0],126)
            self.assertEqual(struct.unpack_from("<b",data,t+25291*64)[0],-126)
            self.assertEqual(struct.unpack_from("<i",data,psqt+2312*32)[0],-3)
            self.assertEqual(struct.unpack_from("<b",data,head+64)[0],64)
            ref = NGP2Network(p)
            trace = {}
            self.assertEqual(m.forward_quantized(features,stm,bucket,trace=trace).tolist(),[0,1])
            for i, expected in enumerate(((-60,-1,0,-1),(70,1,1,1))):
                detail = {}
                ref.evaluate(parse_fen(FIELDS[0]+(" w" if i==0 else " b")),trace=detail)
                self.assertEqual(tuple(detail[k] for k in ("U","D","raw","production")),expected)
                for key,value in trace.items():
                    self.assertEqual(value[i].tolist(),detail[key],key)
            m.t50416_weights.zero_()
            for control in (state,without_t(state)):
                export_state(control,p)
                detail = {}
                NGP2Network(p).evaluate(parse_fen(FIELDS[0]+" w"),trace=detail)
                self.assertEqual([detail[k] for k in ("U","D","raw","production")],[-1979,-1,-30,-34])
                self.assertEqual(m.forward_quantized(features,stm,bucket)[0].item(),-30)

    def test_neighbors(self):
        limit = np.float32(126/254)
        inner = np.nextafter(limit,np.float32(0))
        outer = np.nextafter(limit,np.float32(1))
        good = torch.tensor([limit,-limit,inner,-inner,.25,-.25,0],dtype=torch.float32,requires_grad=True)
        codes = fake_t50416(good)
        self.assertEqual(codes.tolist(),[126,-126,126,-126,64,-64,0])
        codes.sum().backward()
        self.assertEqual(good.grad.tolist(),[254]*7)
        slab = torch.zeros((50416,64))
        slab[-1,:7] = good.detach()
        self.assertEqual(quantize_t50416(slab,64)[-1,:7].tolist(),codes.tolist())
        for bad in (outer,-outer,float("nan"),float("inf"),float("-inf")):
            slab[-1,-1]=float(bad)
            with self.assertRaises(ValueError):
                quantize_t50416(slab,64)
            with self.assertRaises(ValueError):
                fake_t50416(slab[-1])

    def test_rejects(self):
        m = signed()
        state = m.state_dict()
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp,"bad")
            for name,payload in corruptions(export_bytes(state)):
                path.write_bytes(payload)
                with self.subTest(name=name), self.assertRaises(ValueError):
                    NGP2Network(path)
            for key in ("t50416_weights","t50416_marker","ngp2_head_kind","pp3wide_weights","psqt"):
                bad = {k:v for k,v in state.items() if k!=key}
                with self.assertRaises(ValueError):
                    export_state(bad,path)
        for key,value in (("king_map",torch.zeros(64,dtype=torch.long)),("t50416_marker",torch.zeros(33)),
                          ("t50416_weights",m.t50416_weights[:-1]),("t50416_weights",m.t50416_weights.double()),
                          ("sigma_head.weight",torch.zeros(32))):
            with self.assertRaises(ValueError):
                export_bytes({**state,key:value})
        with self.assertRaises(ValueError):
            check_state(state,{"t50416":False})
        with self.assertRaises(ValueError):
            export_bytes(state,3)

    @torch.no_grad()
    def test_proof(self):
        m = signed()
        for sign,limit in ((1,32767),(-1,32768)):
            for miss in (0,1):
                m.b1[0] = sign*(limit-126+miss)/254
                proof = export_ngp2(m.state_dict())[1]["proof"]
                self.assertEqual(proof["margin"],-miss)
                self.assertEqual(proof["dispatch"],"wide" if miss else "compact")
        m.b1[0] = (32767-126)/254
        m.t50416_weights[0,0] = 126/254
        # Rows 0 and 168 compete on a single pawn jump. A queen on a2
        # cannot supply this pawn's contribution on that same square.
        m.w1[4*64+8,0] = 125/254
        self.assertEqual(export_ngp2(m.state_dict())[1]["proof"]["margin"],0)
        m.pp3wide_weights[:4,0] = 1/254
        self.assertEqual(export_ngp2(m.state_dict())[1]["proof"]["margin"],-1)
