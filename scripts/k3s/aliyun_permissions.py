"""Print roles for regional planning. Does not make API calls or grant ROS write access."""
import argparse
import json
import sys

import ecs


def joint_storage(account, bucket, tenant=None):
    """Render an additive RAM policy for an existing bucket. No ROS updates."""
    ecs.require(ecs.matches(account,r"[0-9]{6,32}") and
                ecs.matches(bucket,r"[a-z0-9][a-z0-9-]{1,61}[a-z0-9]"),"invalid account or bucket")
    arn = f"acs:oss:*:{account}:{bucket}"
    rules = [dict(Effect="Allow",Resource=[arn],Action=["oss:GetBucketVersioning"])]
    if tenant is not None:
        ecs.require(ecs.matches(tenant,r"[a-zA-Z0-9][a-zA-Z0-9._-]{0,62}"),"invalid Storage tenant")
        rules.append(dict(Effect="Allow",Resource=[arn+"/"+tenant+"/*"],Action=["oss:GetObjectVersion"]))
    return dict(Version="1",Statement=rules)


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
    if sys.argv[1:2]==["joint-storage"]:
        parser.add_argument("--account",required=True)
        parser.add_argument("--bucket",required=True)
        parser.add_argument("--tenant",help="also allow reading object versions within this tenant")
        print(json.dumps(joint_storage(**vars(parser.parse_args(sys.argv[2:]))),indent=2))
        sys.exit(0)
    for field in ("account", "region", "source", "deploy"):
        parser.add_argument("--"+field, required=True)
    parser.add_argument("document", choices=("trust", "source", "deploy"))
    args = parser.parse_args()
    print(json.dumps(policies(args.account, args.region, args.source, args.deploy)[args.document], indent=2))
