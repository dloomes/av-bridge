variable "bucket_name" {
  description = "Globally unique bucket name, e.g. '<name_prefix>-maps'. Also MAPS_BUCKET on the cloud service."
  type        = string
}

variable "reader_role_names" {
  description = "IAM role names (the cloud ECS task roles) given s3:GetObject on the bucket's objects."
  type        = list(string)
  default     = []
}

variable "noncurrent_version_days" {
  description = "Days a replaced object version is kept before it expires."
  type        = number
  default     = 30
}
