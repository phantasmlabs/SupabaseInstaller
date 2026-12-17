from pathlib import Path
p=Path('lab')
src=Path('prev2/lab').read_text()
src=src.replace('-f "$F/manager.yml"', '-f "$F/manager.yml" -f deploy/docker-compose.manager-ha.yml')
src=src.replace('panel(){ docker compose','panel(){ SOCIAL_GATEWAY_ORIGIN=https://login.local-lab.test docker compose').replace('deploy/docker-compose.manager-ha.yml','deploy/docker-compose.manager-ha.yml -f deploy/docker-compose.social.yml -f deploy/docker-compose.local-social.yml')
src=src.replace('start) full up -d --no-build; panel up -d --no-build --wait provisioner manager;;','''start)
   panel up -d --no-build --no-deps provisioner manager oauth-gateway oauth-gateway-b
   full up -d --no-build
   (cd "$F"; nohup python3 scale.py </dev/null >>scale.log 2>&1 &)
   ;;''').replace('stop) panel stop manager provisioner; full stop;;','''stop)
   if test -f "$F/scale.pid"; then
     pid=$(cat "$F/scale.pid")
     if ps -p "$pid" -o command= | grep -q 'Python scale.py$'; then kill -TERM "$pid"; fi
   fi
   panel stop oauth-gateway oauth-gateway-b manager provisioner
   full --profile burst stop;;''').replace('status) full ps;', 'status) full --profile burst ps;')
p.write_text(src)
