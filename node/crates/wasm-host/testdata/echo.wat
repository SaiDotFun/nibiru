;; Answers with bytes of the caller's choice, so that tests can give the host
;; any JSON a contract could. A message is a JSON string of lowercase hex.
;;
;; execute, query: return the decoded bytes.
;; sudo: sends them as a query and fails with the chain's raw answer in hex.
(module
  (import "env" "query_chain" (func $query_chain (param i32) (result i32)))
  (memory (export "memory") 8)
  (global $free (mut i32) (i32.const 4096))
  ;; Region { offset: 2048, capacity: 9, length: 9 }
  (data (i32.const 1024) "\00\08\00\00\09\00\00\00\09\00\00\00")
  (data (i32.const 2048) "{\22ok\22:{}}")

  (func (export "interface_version_8"))
  (func (export "allocate") (param $size i32) (result i32)
    (local $region i32)
    (local.set $region (global.get $free))
    (i32.store (local.get $region) (i32.add (local.get $region) (i32.const 12)))
    (i32.store offset=4 (local.get $region) (local.get $size))
    (i32.store offset=8 (local.get $region) (i32.const 0))
    (global.set $free (i32.add (local.get $region)
      (i32.and (i32.add (local.get $size) (i32.const 27)) (i32.const -16))))
    (local.get $region))
  (func (export "deallocate") (param i32))

  (func $digit (param $char i32) (result i32)
    (if (result i32) (i32.lt_u (local.get $char) (i32.const 58))
      (then (i32.sub (local.get $char) (i32.const 48)))
      (else (i32.sub (local.get $char) (i32.const 87)))))

  ;; Decodes the string in a region in place and returns the region.
  (func $decode (param $region i32) (result i32)
    (local $in i32) (local $out i32) (local $end i32)
    (local.set $out (i32.load (local.get $region)))
    (local.set $in (i32.add (local.get $out) (i32.const 1)))
    (local.set $end (i32.add (local.get $out)
      (i32.sub (i32.load offset=8 (local.get $region)) (i32.const 1))))
    (block $done
      (loop $next
        (br_if $done (i32.ge_u (local.get $in) (local.get $end)))
        (i32.store8 (local.get $out) (i32.add
          (i32.shl (call $digit (i32.load8_u (local.get $in))) (i32.const 4))
          (call $digit (i32.load8_u offset=1 (local.get $in)))))
        (local.set $in (i32.add (local.get $in) (i32.const 2)))
        (local.set $out (i32.add (local.get $out) (i32.const 1)))
        (br $next)))
    (i32.store offset=8 (local.get $region)
      (i32.sub (local.get $out) (i32.load (local.get $region))))
    (local.get $region))

  (func $hex (param $digit i32) (result i32)
    (if (result i32) (i32.lt_u (local.get $digit) (i32.const 10))
      (then (i32.add (local.get $digit) (i32.const 48)))
      (else (i32.add (local.get $digit) (i32.const 87)))))

  ;; Returns a new region with {"error":"..."} around the bytes in hex.
  (func $error (param $region i32) (result i32)
    (local $in i32) (local $end i32) (local $start i32) (local $out i32)
    (local.set $in (i32.load (local.get $region)))
    (local.set $end (i32.add (local.get $in)
      (i32.load offset=8 (local.get $region))))
    (local.set $region (global.get $free))
    (local.set $start (i32.add (local.get $region) (i32.const 12)))
    (i64.store align=1 (local.get $start) (i64.const 0x22726f727265227b))
    (i32.store16 offset=8 align=1 (local.get $start) (i32.const 0x223a))
    (local.set $out (i32.add (local.get $start) (i32.const 10)))
    (block $done
      (loop $next
        (br_if $done (i32.ge_u (local.get $in) (local.get $end)))
        (i32.store8 (local.get $out) (call $hex
          (i32.shr_u (i32.load8_u (local.get $in)) (i32.const 4))))
        (i32.store8 offset=1 (local.get $out) (call $hex
          (i32.and (i32.load8_u (local.get $in)) (i32.const 15))))
        (local.set $in (i32.add (local.get $in) (i32.const 1)))
        (local.set $out (i32.add (local.get $out) (i32.const 2)))
        (br $next)))
    (i32.store16 align=1 (local.get $out) (i32.const 0x7d22))
    (local.set $out (i32.sub (i32.add (local.get $out) (i32.const 2))
      (local.get $start)))
    (i32.store (local.get $region) (local.get $start))
    (i32.store offset=4 (local.get $region) (local.get $out))
    (i32.store offset=8 (local.get $region) (local.get $out))
    (local.get $region))

  (func (export "instantiate") (param i32 i32 i32) (result i32) (i32.const 1024))
  (func (export "execute") (param i32 i32 i32) (result i32)
    (call $decode (local.get 2)))
  (func (export "query") (param i32 i32) (result i32)
    (call $decode (local.get 1)))
  (func (export "sudo") (param i32 i32) (result i32)
    (call $error (call $query_chain (call $decode (local.get 1)))))
  (func (export "reply") (param i32 i32) (result i32) (i32.const 1024)))
