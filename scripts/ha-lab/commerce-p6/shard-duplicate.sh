#!/usr/bin/env bash
# Run on quiescent disposable databases after the accounting pass.
set -euo pipefail
test "${SBI_COMMERCE_LAB:-}" = on
test "$(docker network inspect -f '{{.Internal}}' sbi-ab16)" = true
test -n "$(docker inspect -f '{{with index .NetworkSettings.Networks "sbi-ab16"}}{{.IPAddress}}{{end}}' ab16-client)"
prefix=$(python3 -c 'import uuid;print(str(uuid.uuid4())[:-1])')
before_a=$(./sql a -Atc 'select stock from public.sbi_products where id=42')
before_d=$(./sql d -Atc 'select stock from public.sbi_products where id=43')
docker exec ab16-client /tmp/probe duplicate "${prefix}0" "${prefix}1"
sleep .5
for n in a b c d e f;do
 case $n in
 a|b|c) bit=0; before=$before_a ;;
 *) bit=1; before=$before_d ;;
 esac
 result=$(./sql "$n" -Atc "select (select count(*) from public.sbi_orders where id='${prefix}$bit'), $before-stock from public.sbi_products where id=$((42+bit))")
 echo "$n orders,debit $result"
 test "$result" = '1|1'
done
