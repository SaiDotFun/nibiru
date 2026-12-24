;; An oracle adapter for tests. Its answer to
;; {"legacy_exchange_rate":{"symbol":"PAIR"}} is PAIR, decoded from lowercase
;; hex. Adapted from echo.wat of the Wasm host's tests.
(module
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

  (func (export "instantiate") (param i32 i32 i32) (result i32) (i32.const 1024))

  ;; Decodes in place, from byte 35 up to the last three.
  (func (export "query") (param $env i32) (param $region i32) (result i32)
    (local $in i32) (local $out i32) (local $end i32)
    (local.set $out (i32.load (local.get $region)))
    (local.set $in (i32.add (local.get $out) (i32.const 35)))
    (local.set $end (i32.add (local.get $out)
      (i32.sub (i32.load offset=8 (local.get $region)) (i32.const 3))))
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
    (local.get $region)))
