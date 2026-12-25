"""Image names are Docker archive tags, matching worker_bundle's exact selection."""
import elastic_pg
import elastic_services
import standard_cache
import standard_havip
import standard_redis
import standard_vip
import v3_pool
import workloads


# Compatibility matrix, not arbitrary semver ranges. Both Postgres builds run 17.6.
SERVICE_PAIRS = {
    "postgres": ("supabase/postgres:17.6.1.136", "public.ecr.aws/supabase/postgres:17.6.1.156"),
    "auth": ("public.ecr.aws/supabase/gotrue:v2.194.0", "supabase/gotrue:v2.199.0"),
    "storage": ("supabase/storage-api:v1.60.4", "public.ecr.aws/supabase/storage-api:v1.67.20"),
    "realtime": ("supabase/realtime:v2.102.3", "supabase/realtime:v2.120.3"),
}
SERVICE_BUILDS = frozenset(tag for pair in SERVICE_PAIRS.values() for tag in pair)
SERVICE_TARGETS = frozenset(pair[1] for pair in SERVICE_PAIRS.values())


def entry_images(config, role):
    tags = {"haproxy:3.0", standard_redis.IMAGE}
    if role != "witness":
        tags.add("nginx:alpine")
        if config.get("cachePublicTable"):
            tags.add(standard_cache.IMAGE.removeprefix("docker.io/"))
    for key, driver in (("entryHaVip", standard_havip), ("entryVIP", standard_vip)):
        if config.get(key):
            tags.add(driver.IMAGE.removeprefix("docker.io/"))
    return frozenset(tags)


def required_images(config, role="mixed"):
    if role not in ("mixed", "witness"):
        raise ValueError("expected mixed or witness")
    tags = entry_images(config, role)
    if role == "witness":
        return tags
    return tags | frozenset((*elastic_services.IMAGES.values(), elastic_services.SOCIAL_AUTH,
                             elastic_pg.IMAGE, v3_pool.IMAGE, workloads.REST_IMAGE,
                             workloads.FUNCTIONS_IMAGE))
