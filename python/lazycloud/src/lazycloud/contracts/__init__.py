from pydantic import BaseModel, ConfigDict


class ContractModel(BaseModel):
    model_config = ConfigDict(extra="forbid", validate_assignment=True)


class APIModel(BaseModel):
    model_config = ConfigDict(defer_build=True, hide_input_in_errors=True)


__all__ = ["APIModel", "ContractModel"]
