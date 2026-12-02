# Network layout — 2+ AZ VPC with paired public + private subnets.
#
# Public subnets host the ALB and NAT gateway(s). Private subnets host
# ECS Fargate tasks + RDS. Private subnets route egress via NAT so tasks
# can pull images from ECR without a public IP.
#
# Subnet CIDRs are derived from vpc_cidr with cidrsubnet so we get
# consistent /20 subnets no matter what the caller picks for vpc_cidr.
# Public subnets get the top half of the space (bits 8..), private the
# next block — leaves the bottom for future reserved subnets (VPN, etc.)
# without a renumber.

locals {
  # Bits added to the parent VPC prefix to carve subnets. For a /16 this
  # gives /20 subnets (4096 addresses each).
  subnet_newbits = 4
}

# -----------------------------------------------------------------------------
# VPC + IGW
# -----------------------------------------------------------------------------

resource "aws_vpc" "this" {
  cidr_block           = var.vpc_cidr
  enable_dns_hostnames = true
  enable_dns_support   = true

  tags = {
    Name = "${var.name_prefix}-vpc"
  }
}

resource "aws_internet_gateway" "this" {
  vpc_id = aws_vpc.this.id

  tags = {
    Name = "${var.name_prefix}-igw"
  }
}

# -----------------------------------------------------------------------------
# Subnets
# -----------------------------------------------------------------------------

resource "aws_subnet" "public" {
  count = length(var.azs)

  vpc_id                  = aws_vpc.this.id
  availability_zone       = var.azs[count.index]
  cidr_block              = cidrsubnet(var.vpc_cidr, local.subnet_newbits, count.index)
  map_public_ip_on_launch = true

  tags = {
    Name = "${var.name_prefix}-public-${var.azs[count.index]}"
    Tier = "public"
  }
}

resource "aws_subnet" "private" {
  count = length(var.azs)

  vpc_id            = aws_vpc.this.id
  availability_zone = var.azs[count.index]
  cidr_block        = cidrsubnet(var.vpc_cidr, local.subnet_newbits, count.index + length(var.azs))

  tags = {
    Name = "${var.name_prefix}-private-${var.azs[count.index]}"
    Tier = "private"
  }
}

# -----------------------------------------------------------------------------
# NAT — one per AZ when single_nat_gateway = false (prod).
# -----------------------------------------------------------------------------

resource "aws_eip" "nat" {
  count = var.single_nat_gateway ? 1 : length(var.azs)

  domain     = "vpc"
  depends_on = [aws_internet_gateway.this]

  tags = {
    Name = "${var.name_prefix}-nat-eip-${count.index}"
  }
}

resource "aws_nat_gateway" "this" {
  count = var.single_nat_gateway ? 1 : length(var.azs)

  allocation_id = aws_eip.nat[count.index].id
  subnet_id     = aws_subnet.public[count.index].id

  tags = {
    Name = "${var.name_prefix}-nat-${count.index}"
  }

  depends_on = [aws_internet_gateway.this]
}

# -----------------------------------------------------------------------------
# Route tables — one public (shared), N private (one per NAT).
# -----------------------------------------------------------------------------

resource "aws_route_table" "public" {
  vpc_id = aws_vpc.this.id

  route {
    cidr_block = "0.0.0.0/0"
    gateway_id = aws_internet_gateway.this.id
  }

  tags = {
    Name = "${var.name_prefix}-rt-public"
  }
}

resource "aws_route_table_association" "public" {
  count = length(var.azs)

  subnet_id      = aws_subnet.public[count.index].id
  route_table_id = aws_route_table.public.id
}

resource "aws_route_table" "private" {
  count = var.single_nat_gateway ? 1 : length(var.azs)

  vpc_id = aws_vpc.this.id

  route {
    cidr_block     = "0.0.0.0/0"
    nat_gateway_id = aws_nat_gateway.this[count.index].id
  }

  tags = {
    Name = "${var.name_prefix}-rt-private-${count.index}"
  }
}

resource "aws_route_table_association" "private" {
  count = length(var.azs)

  subnet_id      = aws_subnet.private[count.index].id
  route_table_id = var.single_nat_gateway ? aws_route_table.private[0].id : aws_route_table.private[count.index].id
}

# -----------------------------------------------------------------------------
# S3 gateway endpoint
# -----------------------------------------------------------------------------
# Free: S3 traffic from the private subnets (map tiles and postcode data
# for internal/maps, ECR image layers) stays on the AWS network instead of
# going through the NAT gateway, which bills per GB. A gateway endpoint
# adds a prefix-list route to each private route table; the AWS provider
# leaves vpce routes out of aws_route_table's inline routes, so the route
# tables above don't drift.

# The service name comes from the endpoint-service lookup rather than
# "com.amazonaws.${region}.s3": aws_region's name/id are deprecated in AWS
# provider 6.x and its replacement (region) doesn't exist in 5.x, while this
# data source works unchanged on both.
data "aws_vpc_endpoint_service" "s3" {
  service      = "s3"
  service_type = "Gateway"
}

resource "aws_vpc_endpoint" "s3" {
  vpc_id            = aws_vpc.this.id
  service_name      = data.aws_vpc_endpoint_service.s3.service_name
  vpc_endpoint_type = "Gateway"
  route_table_ids   = aws_route_table.private[*].id

  tags = {
    Name = "${var.name_prefix}-s3"
  }
}
