"""Print roles for regional planning. Does not make API calls or grant ROS write access."""
import argparse
import json

import ecs


def policies(account, region, source, deploy):
    ecs.require(ecs.matches(account, r"[0-9]{6,32}") and ecs.matches(region, ecs._FIELDS["region"])
                and all(ecs.matches(name, "[a-zA-Z0-9-]{1,64}") for name in (source, deploy))
                and source.lower() != deploy.lower(), "invalid account, region or role")
    role = f"acs:ram::{account}:role/"
    cloud = f"acs:ecs:{region}:{account}:"
    def policy(*rules):
        return dict(Version="1", Statement=list(rules))

    return dict(
        trust=policy(dict(Effect="Allow", Action="sts:AssumeRole", Principal=dict(RAM=[role+source]))),
        source=policy(dict(Effect="Allow", Action="sts:AssumeRole", Resource=role+deploy)),
        deploy=policy(
            dict(Effect="Allow", Action=["ecs:DescribeInstances", "ecs:DescribeInstanceRamRole"],
                 Resource=[cloud+"instance/*", f"acs:ram:*:{account}:role/*"]),
            dict(Effect="Allow", Action="ecs:DescribeImages", Resource=cloud+"image/*"),
            dict(Effect="Allow", Action=["ecs:DescribeAvailableResource", "ecs:DescribePrice"], Resource="*")))


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__, allow_abbrev=False)
    for field in ("account", "region", "source", "deploy"):
        parser.add_argument("--"+field, required=True)
    parser.add_argument("document", choices=("trust", "source", "deploy"))
    args = parser.parse_args()
    print(json.dumps(policies(args.account, args.region, args.source, args.deploy)[args.document], indent=2))
